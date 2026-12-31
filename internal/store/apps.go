package store

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// AppPrefix and AppSecretPrefix say what a pass and a secret are, so that a leaked one is recognised.
	AppPrefix       = "at_test_"
	AppSecretPrefix = "as_test_"
	// PassMinutes is how long a pass works.
	PassMinutes = 15
	// AppEventReceived is the outbox event of something that an app reported.
	AppEventReceived = "app_event.received"
)

// PassProblem is why an app gets no pass, in the words that OAuth uses.
type PassProblem string

func (p PassProblem) Error() string { return string(p) }

var (
	ErrAppRequest    = errors.New("the app may not ask for this sign-in")
	ErrPersonMissing = errors.New("the app has no such person")
	ErrEventType     = errors.New("unknown event type")
)

// Apps lets CosmicForge's own apps in, and people in to them.
type Apps struct{ Pool *pgxpool.Pool }

func pass() string { return AppPrefix + NewSecret() }

// Pass swaps an app's secret for its own pass.
func (a Apps) Pass(ctx context.Context, code, secret string, scopes []string) (token string, granted []string, tenant string, e error) {
	token = pass()
	var problem string
	var shop *string
	e = a.Pool.QueryRow(ctx, "select problem,scopes,tenant_id::text from cufs.app_pass($1,$2,$3,$4)", code, Digest(secret), Digest(token), scopes).Scan(&problem, &granted, &shop)
	if e == nil && problem != "" {
		e = PassProblem(problem)
	}
	if e != nil {
		return "", nil, "", e
	}
	return token, granted, *shop, nil
}

// Principal is who an app's own pass speaks for in this shop.
func (a Apps) Principal(ctx context.Context, token, tenant string) (identity.Principal, error) {
	p := identity.Principal{Issuer: identity.AppIssuer, Role: identity.KeyRole, TenantID: tenant}
	var scopes []string
	e := a.Pool.QueryRow(ctx, "select app_id::text,application_id::text,scopes from cufs.app_principal($1,$2)", Digest(token), tenant).Scan(&p.Subject, &p.ApplicationID, &scopes)
	if errors.Is(e, pgx.ErrNoRows) {
		return identity.Principal{}, identity.ErrUnauthenticated
	}
	if e != nil {
		return identity.Principal{}, errors.Join(identity.ErrUnavailable, e)
	}
	p.Scopes = strings.Join(scopes, " ")
	return p, nil
}

// EndPass stops a pass before its time. An unknown pass is no error; a wrong secret is.
func (a Apps) EndPass(ctx context.Context, code, secret, token string) error {
	var known bool
	e := a.Pool.QueryRow(ctx, "select cufs.revoke_app_pass($1,$2,$3)", code, Digest(secret), Digest(token)).Scan(&known)
	if e == nil && !known {
		e = PassProblem("invalid_client")
	}
	return e
}

// SignInAsk is an app's request that a person signs in to it.
type SignInAsk struct {
	App, Redirect, Challenge, Nonce string
	Shares                          []string
}

// SignInApp tells a signed-in person which app asks, and what they agreed to share with it before.
func (a Apps) SignInApp(ctx context.Context, session string, ask SignInAsk) (name string, shared []string, e error) {
	e = a.Pool.QueryRow(ctx, "select name,shares from cufs.sign_in_app($1,$2,$3)", Digest(session), ask.App, ask.Redirect).Scan(&name, &shared)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrAppRequest
	}
	return
}

// Allow gives the code that the person's browser takes back to the app.
func (a Apps) Allow(ctx context.Context, session string, ask SignInAsk) (string, error) {
	code := NewSecret()
	var ok bool
	e := a.Pool.QueryRow(ctx, "select cufs.allow_app($1,$2,$3,$4,$5,$6,$7)", Digest(session), ask.App, ask.Redirect, ask.Challenge, ask.Nonce, ask.Shares, Digest(code)).Scan(&ok)
	if e == nil && !ok {
		e = ErrAppRequest
	}
	return code, e
}

// SignedIn is the person that an app learns about.
type SignedIn struct {
	Subject    string
	Email      *string
	Nonce      *string
	Shares     []string
	SignedInAt time.Time
}

// Exchange swaps a code for a pass that speaks for the person. subject is the app's own number for them, or empty.
func (a Apps) Exchange(ctx context.Context, app, secret, code, redirect, challenge, subject string) (token string, out SignedIn, e error) {
	token = pass()
	var problem string
	var id *string
	var at *time.Time
	e = a.Pool.QueryRow(ctx, "select problem,subject::text,email,nonce,shares,signed_in_at from cufs.exchange_app_code($1,$2,$3,$4,$5,nullif($6,''),$7)",
		app, Digest(secret), Digest(code), redirect, challenge, subject, Digest(token)).Scan(&problem, &id, &out.Email, &out.Nonce, &out.Shares, &at)
	if e == nil && problem != "" {
		e = PassProblem(problem)
	}
	if e != nil {
		return "", SignedIn{}, e
	}
	out.Subject, out.SignedInAt = *id, *at
	return token, out, nil
}

// PassHolder is the person that a pass from a sign-in speaks for.
func (a Apps) PassHolder(ctx context.Context, token string) (subject string, email *string, e error) {
	e = a.Pool.QueryRow(ctx, "select subject::text,email from cufs.pass_holder($1)", Digest(token)).Scan(&subject, &email)
	if errors.Is(e, pgx.ErrNoRows) {
		e = identity.ErrUnauthenticated
	}
	return
}

// MyApp is an app that a person signed in to.
type MyApp struct {
	Code        string    `json:"app"`
	Name        string    `json:"name"`
	Shares      []string  `json:"shares"`
	ConnectedAt time.Time `json:"connected_at"`
}

func (a Apps) MyApps(ctx context.Context, session string) ([]MyApp, error) {
	rows, e := a.Pool.Query(ctx, "select code,name,shares,connected_at from cufs.my_apps($1)", Digest(session))
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]MyApp{}, rows, pgx.RowToStructByPos[MyApp])
}

// Disconnect ends what the person shares with an app, at once.
func (a Apps) Disconnect(ctx context.Context, session, app string) error {
	var ok bool
	e := a.Pool.QueryRow(ctx, "select cufs.disconnect_app($1,$2)", Digest(session), app).Scan(&ok)
	if e == nil && !ok {
		e = ErrNotFound
	}
	return e
}

// Person is somebody as one app knows them. The ID is the app's alone: another app has a different one for the same person.
type Person struct {
	ID        string    `json:"id"`
	Subject   *string   `json:"subject_ref"`
	Roles     []string  `json:"roles"`
	Connected bool      `json:"connected"`
	CreatedAt time.Time `json:"created_at"`
}

// NewPerson is what an app tells about somebody: its own number for them and what they are in the app.
type NewPerson struct {
	Subject string   `json:"subject_ref"`
	Roles   []string `json:"roles"`
}

func (f Financial) person(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, app string, id, subject *string) (Person, error) {
	rows, e := q.Query(ctx, "select id::text,subject_ref,roles,connected,created_at from cufs.app_person($1,$2::uuid,$3)", app, id, subject)
	if e != nil {
		return Person{}, e
	}
	out, e := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Person])
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrPersonMissing
	}
	return out, e
}

// Person finds a person of the app by ID, or by the app's own number.
func (f Financial) Person(ctx context.Context, p identity.Principal, id, subject *string) (Person, error) {
	if !p.Allows("people") {
		return Person{}, ErrForbidden
	}
	return f.person(ctx, f.Pool, p.Subject, id, subject)
}

// PutPerson adds a person of the app, or changes what they are in it.
func (f Financial) PutPerson(ctx context.Context, p identity.Principal, in NewPerson) (out Person, known bool, e error) {
	if !p.Allows("people") {
		return out, false, ErrForbidden
	}
	if !financial.ValidOpaque(in.Subject) || !financial.ValidRoles(in.Roles) {
		return out, false, ErrInvalid
	}
	in.Roles = slices.Sorted(slices.Values(in.Roles))
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var created bool
		if e := tx.QueryRow(ctx, "select created from cufs.put_app_person($1,$2,$3)", p.Subject, in.Subject, in.Roles).Scan(&created); e != nil {
			return e
		}
		known = !created
		var e error
		out, e = f.person(ctx, tx, p.Subject, nil, &in.Subject)
		return e
	})
	return
}

// AppEventType is something an app may report.
type AppEventType struct {
	Type          string `json:"type"`
	SchemaVersion int    `json:"schema_version"`
	Subject       string `json:"subject"`
	Outcome       string `json:"outcome"`
	About         string `json:"description"`
}

func (f Financial) AppEventTypes(ctx context.Context) ([]AppEventType, error) {
	rows, e := f.Pool.Query(ctx, "select type,schema_version,subject,outcome,about from cufs.app_event_types order by subject,type,schema_version")
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[AppEventType])
}

// EventKey is the public key that the app signs its events with, and the name it signs under.
func (f Financial) EventKey(ctx context.Context, p identity.Principal) (code string, key ed25519.PublicKey, e error) {
	if !p.Allows("send_events") && !p.Allows("signal") {
		return "", nil, ErrForbidden
	}
	var raw []byte
	e = f.Pool.QueryRow(ctx, "select code,event_key from cufs.app_event_key($1)", p.Subject).Scan(&code, &raw)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrForbidden
	}
	return code, raw, e
}

// AppEvent is a reported event and what became of it.
type AppEvent struct {
	ID            string     `json:"id"`
	App           string     `json:"app"`
	EventID       string     `json:"event_id"`
	Type          string     `json:"event_type"`
	SchemaVersion int        `json:"schema_version"`
	Reference     string     `json:"reference"`
	EntityVersion int        `json:"entity_version"`
	Payment       *string    `json:"payment_id"`
	State         string     `json:"state"`
	OccurredAt    time.Time  `json:"occurred_at"`
	ReceivedAt    time.Time  `json:"received_at"`
	HandledAt     *time.Time `json:"handled_at"`
}

const appEventColumns = `select id::text,producer,event_id::text,event_type,schema_version,reference,entity_version,intent_id::text,state,occurred_at,received_at,handled_at
 from cufs.app_events where tenant_id=$1 and mode='sandbox'`

func readAppEvents(ctx context.Context, tx pgx.Tx, more string, args ...any) ([]AppEvent, error) {
	rows, e := tx.Query(ctx, appEventColumns+more, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]AppEvent{}, rows, pgx.RowToStructByPos[AppEvent])
}

// ReceiveAppEvent keeps a signed event and queues it. The same event again gives the first answer; another one under the same
// ID is a conflict. The caller has checked the signature.
func (f Financial) ReceiveAppEvent(ctx context.Context, p identity.Principal, in financial.AppEvent, body []byte, signature string) (out AppEvent, replay bool, e error) {
	if !p.Allows("send_events") || in.Tenant != p.TenantID {
		return out, false, ErrForbidden
	}
	if in.Validate(time.Now()) != nil {
		return out, false, ErrInvalid
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, `insert into cufs.app_events(tenant_id,mode,app_id,producer,event_id,event_type,schema_version,occurred_at,jurisdiction,reference,
  entity_version,app_person_id,intent_id,correlation_id,causation_id,body,body_hash,signature)
  values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) on conflict(tenant_id,mode,app_id,event_id) do nothing returning id::text`,
			p.TenantID, p.Subject, in.Producer, in.ID, in.Type, in.SchemaVersion, in.OccurredAt, in.Jurisdiction, in.Payload.Reference, in.EntityVersion,
			in.Actor, in.Intent, in.Correlation, in.Causation, string(body), Digest(string(body)), signature).Scan(&id)
		var pg *pgconn.PgError
		switch {
		case errors.Is(e, pgx.ErrNoRows):
			var old string
			if e = tx.QueryRow(ctx, "select id::text,body_hash from cufs.app_events where tenant_id=$1 and mode='sandbox' and app_id=$2 and event_id=$3", p.TenantID, p.Subject, in.ID).Scan(&id, &old); e != nil {
				return e
			}
			if old != Digest(string(body)) {
				return ErrConflict
			}
			replay = true
		case errors.As(e, &pg) && pg.Code == "CF001":
			return ErrPersonMissing
		case errors.As(e, &pg) && pg.Code == "CF002":
			return ErrPaymentNotFound
		case isMissing(e):
			return ErrEventType
		case e != nil:
			return e
		default:
			if e = f.event(ctx, tx, p, AppEventReceived, id); e != nil {
				return e
			}
		}
		return one(&out)(readAppEvents(ctx, tx, " and id=$2", p.TenantID, id))
	})
	return
}

// AppFilter narrows the lists of what apps reported.
type AppFilter struct {
	Payment, Reference, State string
	Limit, Offset             int
}

// AppEvents lists what apps reported, the newest first.
func (f Financial) AppEvents(ctx context.Context, p identity.Principal, in AppFilter) (out []AppEvent, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	const where = ` and ($2='' or intent_id::text=$2) and ($3='' or reference=$3) and ($4='' or state=$4)`
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx, "select count(*) from cufs.app_events where tenant_id=$1 and mode='sandbox'"+where, p.TenantID, in.Payment, in.Reference, in.State).Scan(&total)
		if e != nil {
			return e
		}
		out, e = readAppEvents(ctx, tx, where+" order by received_at desc,id desc limit $5 offset $6", p.TenantID, in.Payment, in.Reference, in.State, in.Limit, in.Offset)
		return e
	})
	return
}

// AppOutcome is what became of one appointment, order, trip or booking, as far as its app reported.
type AppOutcome struct {
	App           string    `json:"app"`
	Subject       string    `json:"subject"`
	Reference     string    `json:"reference"`
	Outcome       string    `json:"outcome"`
	EntityVersion int       `json:"entity_version"`
	Payment       *string   `json:"payment_id"`
	OccurredAt    time.Time `json:"occurred_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (f Financial) AppOutcomes(ctx context.Context, p identity.Principal, in AppFilter) (out []AppOutcome, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	const from = ` from cufs.app_outcomes o join cufs.app_events v on (v.tenant_id,v.mode,v.id)=(o.tenant_id,o.mode,o.event)
 where o.tenant_id=$1 and o.mode='sandbox' and ($2='' or o.intent_id::text=$2) and ($3='' or o.reference=$3)`
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*)"+from, p.TenantID, in.Payment, in.Reference).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, "select v.producer,o.subject,o.reference,o.outcome,o.entity_version,o.intent_id::text,o.occurred_at,o.updated_at"+from+
			" order by o.updated_at desc,o.app_id,o.subject,o.reference limit $4 offset $5", p.TenantID, in.Payment, in.Reference, in.Limit, in.Offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]AppOutcome{}, rows, pgx.RowToStructByPos[AppOutcome])
		return e
	})
	return
}

// ConnectedApp is an app as CosmicForge set it up.
type ConnectedApp struct {
	Code        string   `json:"app"`
	Name        string   `json:"name"`
	Merchant    string   `json:"merchant_id"`
	Application string   `json:"application_id"`
	Scopes      []string `json:"scopes"`
	Redirects   []string `json:"redirect_uris"`
	EventKey    string   `json:"event_key"`
	Active      bool     `json:"active"`
	Secrets     int      `json:"working_secrets"`
}

var appCode = regexp.MustCompile(`^[a-z][a-z0-9-]{1,29}$`)

// AppScopes are what an app can be allowed.
var AppScopes = []string{"read", "payments", "people", "events", "sign_in", "signals"}

func (in *ConnectedApp) check() ([]byte, error) {
	in.Name = strings.TrimSpace(in.Name)
	if !appCode.MatchString(in.Code) || in.Name == "" || len([]rune(in.Name)) > 60 || strings.ContainsFunc(in.Name, func(r rune) bool { return r < 32 || r == 127 }) {
		return nil, errors.New("give a short code such as healthnet, and a name of at most 60 characters")
	}
	if !uuid.MatchString(in.Merchant) || !uuid.MatchString(in.Application) {
		return nil, errors.New("give the ID of the merchant and of its application")
	}
	for i, s := range in.Scopes {
		if !slices.Contains(AppScopes, s) || slices.Contains(in.Scopes[:i], s) {
			return nil, errors.New("scopes are some of: " + strings.Join(AppScopes, ", "))
		}
	}
	for _, v := range in.Redirects {
		u, e := url.Parse(v)
		// A phone app comes back through an https address too, so another app cannot take the answer.
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(v, "*") || len(v) > 500 {
			return nil, errors.New("a return address is a full https address, without # or *")
		}
	}
	if len(in.Scopes) == 0 || len(in.Redirects) > 10 || (slices.Contains(in.Scopes, "sign_in") && len(in.Redirects) == 0) {
		return nil, errors.New("give at least one scope, and for sign_in 1 to 10 return addresses")
	}
	if in.EventKey == "" {
		if slices.Contains(in.Scopes, "events") || slices.Contains(in.Scopes, "signals") {
			return nil, errors.New("events and signals need the app's public Ed25519 key")
		}
		return nil, nil
	}
	key, e := base64.StdEncoding.DecodeString(in.EventKey)
	if e != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("the event key is the app's public Ed25519 key: 32 bytes in base64")
	}
	return key, nil
}

// SetApp adds an app, or changes one. Its code, merchant and application stay as they are. A stopped app works again.
func (m Merchants) SetApp(ctx context.Context, in ConnectedApp) error {
	key, e := in.check()
	if e != nil {
		return e
	}
	if in.Redirects == nil {
		in.Redirects = []string{}
	}
	e = m.change(ctx, in.Merchant, func(tx pgx.Tx) error {
		if e := Scope(ctx, tx, in.Merchant); e != nil {
			return e
		}
		var ok bool
		e := tx.QueryRow(ctx, `insert into cufs.connected_apps as a(code,name,tenant_id,application_id,scopes,redirect_uris,event_key) values($1,$2,$3,$4,$5,$6,$7)
  on conflict(code) do update set name=excluded.name,scopes=excluded.scopes,redirect_uris=excluded.redirect_uris,event_key=excluded.event_key,active=true,updated_at=now()
  where a.tenant_id=excluded.tenant_id and a.application_id=excluded.application_id returning true`, in.Code, in.Name, in.Merchant, in.Application, in.Scopes, in.Redirects, key).Scan(&ok)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrAppElsewhere
		}
		if isMissing(e) {
			return ErrApplicationMissing
		}
		if e != nil {
			return e
		}
		return audit(ctx, tx, in.Merchant, "app.set "+in.Code+" scopes="+strings.Join(in.Scopes, "+"))
	})
	return appFailed("set the app", e)
}

var (
	ErrAppElsewhere       = errors.New("this code belongs to an app of another merchant or application")
	ErrApplicationMissing = errors.New("the merchant has no application with that ID")
	ErrAppMissing         = errors.New("no active app with that code")
)

func appFailed(what string, e error) error {
	for _, known := range []error{nil, ErrAppElsewhere, ErrApplicationMissing, ErrAppMissing, ErrMerchantNotFound} {
		if errors.Is(e, known) {
			return e
		}
	}
	return failed(what, e)
}

// AppSecret makes a new secret, shown this once. The ones before it stop working after a day.
func (m Merchants) AppSecret(ctx context.Context, code string) (secret string, e error) {
	secret = AppSecretPrefix + NewSecret()
	e = pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		var id, tenant string
		e := tx.QueryRow(ctx, "select id::text,tenant_id::text from cufs.connected_apps where code=$1 and active for update", code).Scan(&id, &tenant)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrAppMissing
		}
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "update cufs.app_secrets set expires_at=now()+interval '1 day' where app_id=$1 and expires_at is null", id); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "insert into cufs.app_secrets(secret_hash,app_id) values($1,$2)", Digest(secret), id); e != nil {
			return e
		}
		return audit(ctx, tx, tenant, "app.secret "+code)
	})
	if e != nil {
		return "", appFailed("make the secret", e)
	}
	return secret, nil
}

// StopApp ends every secret and pass of an app at once. SetApp and a new secret start it again.
func (m Merchants) StopApp(ctx context.Context, code string) error {
	return appFailed("stop the app", pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		var id, tenant string
		e := tx.QueryRow(ctx, "update cufs.connected_apps set active=false,updated_at=now() where code=$1 and active returning id::text,tenant_id::text", code).Scan(&id, &tenant)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrAppMissing
		}
		for _, q := range []string{"update cufs.app_secrets set expires_at=now() where app_id=$1 and (expires_at is null or expires_at>now())", "update cufs.app_tokens set revoked_at=now() where app_id=$1 and revoked_at is null"} {
			if e == nil {
				_, e = tx.Exec(ctx, q, id)
			}
		}
		if e != nil {
			return e
		}
		return audit(ctx, tx, tenant, "app.stopped "+code)
	}))
}

// Apps lists the apps, also the stopped ones.
func (m Merchants) Apps(ctx context.Context) ([]ConnectedApp, error) {
	rows, e := m.Pool.Query(ctx, `select a.code,a.name,a.tenant_id::text,a.application_id::text,a.scopes,a.redirect_uris,coalesce(encode(a.event_key,'base64'),''),a.active,
 (select count(*)::int from cufs.app_secrets s where s.app_id=a.id and (s.expires_at is null or s.expires_at>now())) from cufs.connected_apps a order by a.code`)
	if e != nil {
		return nil, failed("list the apps", e)
	}
	return pgx.AppendRows([]ConnectedApp{}, rows, pgx.RowToStructByPos[ConnectedApp])
}
