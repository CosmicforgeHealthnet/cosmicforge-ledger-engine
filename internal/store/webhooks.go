package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// MaxEndpoints is how many webhook endpoints a shop may have.
const MaxEndpoints = 10

// ErrTooManyEndpoints means the shop already has MaxEndpoints endpoints.
var ErrTooManyEndpoints = errors.New("too many webhook endpoints")

// Endpoint is a webhook endpoint as people see it. Its secret is never part of it.
type Endpoint struct {
	ID            string     `json:"id"`
	URL           string     `json:"url"`
	Description   *string    `json:"description"`
	Events        []string   `json:"events"`
	Enabled       bool       `json:"enabled"`
	CreatedBy     string     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	RotatingUntil *time.Time `json:"rotating_until"` // until then the old secret signs too
	LastDelivery  *time.Time `json:"last_delivered_at"`
	Failing       int        `json:"failing"` // deliveries being tried again or given up on in the last day
	// Nonce makes the signing secret together with the server's key. It never leaves the server.
	Nonce string `json:"-"`
	// KeyID names the main key that it needs. Once that key was replaced, the secret is kept sealed instead.
	KeyID  string `json:"-"`
	sealed []byte
}

// EndpointInput is what a person sends to make or change an endpoint. A change leaves out what stays.
type EndpointInput struct {
	URL         *string   `json:"url"`
	Description *string   `json:"description"`
	Events      *[]string `json:"events"`
	Enabled     *bool     `json:"enabled"`
}

// Normal checks the input and tidies it. Making an endpoint needs an address and events.
func (in EndpointInput) Normal(creating bool) (EndpointInput, error) {
	if creating && (in.URL == nil || in.Events == nil) {
		return in, ErrInvalid
	}
	if in.URL != nil {
		u, e := webhook.CheckURL(*in.URL)
		if e != nil {
			return in, e
		}
		in.URL = &u
	}
	if in.Description != nil {
		d := strings.TrimSpace(*in.Description)
		if len([]rune(d)) > 100 || strings.ContainsFunc(d, func(r rune) bool { return r < 32 || r == 127 }) {
			return in, ErrInvalid
		}
		in.Description = &d
	}
	if in.Events != nil {
		ev := slices.Clone(*in.Events)
		slices.Sort(ev)
		ev = slices.Compact(ev)
		if len(ev) == 0 || len(ev) != len(*in.Events) || !all(ev, webhook.KnownEvent) {
			return in, ErrInvalid
		}
		in.Events = &ev
	}
	return in, nil
}
func all[T any](s []T, f func(T) bool) bool {
	return !slices.ContainsFunc(s, func(v T) bool { return !f(v) })
}

func newNonce() string { return rand.Text() }

const endpointColumns = `e.id::text,e.url,e.description,e.events,e.enabled,e.created_by,e.created_at,e.updated_at,
 case when e.previous_until>now() then e.previous_until end,e.secret_nonce,
 (select max(d.finished_at) from cufs.webhook_deliveries d where (d.tenant_id,d.mode,d.endpoint_id)=(e.tenant_id,e.mode,e.id) and d.state='delivered'),
 (select count(*) from cufs.webhook_deliveries d where (d.tenant_id,d.mode,d.endpoint_id)=(e.tenant_id,e.mode,e.id)
   and d.state in ('retrying','failed') and d.created_at>now()-interval '1 day')::int,coalesce(cufs.key_of(e.key_id),''),e.sealed_secret`

func scanEndpoint(row pgx.Row) (out Endpoint, e error) {
	e = row.Scan(&out.ID, &out.URL, &out.Description, &out.Events, &out.Enabled, &out.CreatedBy, &out.CreatedAt, &out.UpdatedAt,
		&out.RotatingUntil, &out.Nonce, &out.LastDelivery, &out.Failing, &out.KeyID, &out.sealed)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return
}
func endpointByID(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (Endpoint, error) {
	q := `select ` + endpointColumns + ` from cufs.webhook_endpoints e where e.tenant_id=$1 and e.mode='sandbox' and e.id=$2`
	if lock {
		q += ` for update`
	}
	return scanEndpoint(tx.QueryRow(ctx, q, tenant, id))
}

// Endpoints lists a shop's webhook endpoints, newest first.
func (f Financial) Endpoints(ctx context.Context, p identity.Principal) (out []Endpoint, e error) {
	out = []Endpoint{}
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select `+endpointColumns+` from cufs.webhook_endpoints e where e.tenant_id=$1 and e.mode='sandbox' order by e.created_at desc, e.id`, p.TenantID)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Endpoint, error) { return scanEndpoint(r) })
		return e
	})
	return
}

// Endpoint gives one of the shop's endpoints.
func (f Financial) Endpoint(ctx context.Context, p identity.Principal, id string) (out Endpoint, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) (x error) {
		out, x = endpointByID(ctx, tx, p.TenantID, id, false)
		return x
	})
	return
}

// CreateEndpoint makes an endpoint. The caller turns its nonce into the secret and shows it this once.
func (f Financial) CreateEndpoint(ctx context.Context, p identity.Principal, in EndpointInput) (out Endpoint, e error) {
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	if in, e = in.Normal(true); e != nil {
		return out, e
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		x := tx.QueryRow(ctx, `insert into cufs.webhook_endpoints(tenant_id,mode,url,description,events,secret_nonce,created_by,key_id)
  values($1,'sandbox',$2,nullif($3,''),$4,$5,$6,nullif($7,'')) returning id::text`, p.TenantID, *in.URL, in.Description, *in.Events, newNonce(), Actor(p), f.MainKey.ID()).Scan(&id)
		var pg *pgconn.PgError
		if errors.As(x, &pg) && pg.Code == "23514" && strings.Contains(pg.Message, "too many") {
			return ErrTooManyEndpoints
		}
		if x != nil {
			return x
		}
		if out, x = endpointByID(ctx, tx, p.TenantID, id, false); x != nil {
			return x
		}
		return f.event(ctx, tx, p, "webhook_endpoint.created", id)
	})
	return
}

// UpdateEndpoint changes the address, description, events or whether it is on. A disabled endpoint gets
// nothing new, and what is waiting for it stops being tried.
func (f Financial) UpdateEndpoint(ctx context.Context, p identity.Principal, id string, in EndpointInput) (out Endpoint, e error) {
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	if in, e = in.Normal(false); e != nil {
		return out, e
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, x := endpointByID(ctx, tx, p.TenantID, id, true); x != nil {
			return x
		}
		var events []string
		if in.Events != nil {
			events = *in.Events
		}
		if _, x := tx.Exec(ctx, `update cufs.webhook_endpoints set url=coalesce($3,url),
   description=case when $4::text is null then description else nullif($4,'') end,
   events=coalesce($5,events),enabled=coalesce($6,enabled),updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2`,
			p.TenantID, id, in.URL, in.Description, events, in.Enabled); x != nil {
			return x
		}
		var x error
		if out, x = endpointByID(ctx, tx, p.TenantID, id, false); x != nil {
			return x
		}
		return f.event(ctx, tx, p, "webhook_endpoint.updated", id)
	})
	return
}

// RotateEndpointSecret makes a new secret. For a day the old one signs as well, unless that would be unsafe:
// with now=true the old secret stops at once, for when it may have leaked.
func (f Financial) RotateEndpointSecret(ctx context.Context, p identity.Principal, id string, now bool) (out Endpoint, e error) {
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		old, x := endpointByID(ctx, tx, p.TenantID, id, true)
		if x != nil {
			return x
		}
		var prev *string
		var until *time.Time
		var kept []byte
		if !now {
			t := time.Now().Add(24 * time.Hour)
			prev, until = &old.Nonce, &t
			if old.sealed != nil || old.KeyID != f.MainKey.ID() { // the new secret comes from another key than the old one
				secret, x := f.MainKey.WebhookSecretOf(old.KeyID, id, old.Nonce, old.sealed)
				if x == nil {
					kept, x = f.MainKey.KeepWebhookSecret(id, secret)
				}
				if x != nil {
					return x
				}
			}
		}
		if _, x = tx.Exec(ctx, `update cufs.webhook_endpoints set secret_nonce=$3,previous_nonce=$4,previous_until=$5,updated_at=now(),key_id=nullif($6,''),sealed_secret=null,sealed_previous=$7
   where tenant_id=$1 and mode='sandbox' and id=$2`, p.TenantID, id, newNonce(), prev, until, f.MainKey.ID(), kept); x != nil {
			return x
		}
		if out, x = endpointByID(ctx, tx, p.TenantID, id, false); x != nil {
			return x
		}
		return f.event(ctx, tx, p, "webhook_endpoint.secret_rotated", id)
	})
	return
}

// WebhookQueue sends deliveries. The job publisher is one; the API uses it for test events.
type WebhookQueue interface {
	QueueWebhook(ctx context.Context, tx pgx.Tx, tenant, delivery string) error
}

// SendTestEvent sends a made-up event to an enabled endpoint, so a shop can check its server. It moves no money.
func (f Financial) SendTestEvent(ctx context.Context, p identity.Principal, id string) (delivery string, e error) {
	if !p.Allows("manage") {
		return "", ErrForbidden
	}
	q, ok := f.Publisher.(WebhookQueue)
	if !ok {
		return "", errors.New("webhook queue unavailable")
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		ep, x := endpointByID(ctx, tx, p.TenantID, id, false)
		if x != nil {
			return x
		}
		if !ep.Enabled {
			return ErrConflict
		}
		body, _ := json.Marshal(map[string]any{"id": "evt_test_" + strings.ToLower(newNonce()), "type": webhook.TestEvent, "created_at": time.Now().UTC(),
			"livemode": false, "data": map[string]any{"object": "test", "endpoint_id": id, "message": "This is a test event from CosmicForge Pay. No money moved."}})
		if x = tx.QueryRow(ctx, `insert into cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_type,payload) values($1,'sandbox',$2,$3,$4) returning id::text`,
			p.TenantID, id, webhook.TestEvent, body).Scan(&delivery); x != nil {
			return x
		}
		return q.QueueWebhook(ctx, tx, p.TenantID, delivery)
	})
	return
}
