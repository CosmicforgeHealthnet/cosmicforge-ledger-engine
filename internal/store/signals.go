package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrTooManySignals means that an app reported as many as it may in 24 hours, so a broken or stolen one cannot hold up everybody.
var ErrTooManySignals = errors.New("too many fraud signals in 24 hours")

// Signal is a fraud signal as the app that reported it sees it. It never learns what other apps said.
type Signal struct {
	ID         string    `json:"id"`
	SignalID   string    `json:"signal_id"`
	PersonID   string    `json:"person_id"`
	Kind       string    `json:"kind"`
	Strength   string    `json:"strength"`
	Reference  *string   `json:"reference"`
	State      string    `json:"state"`
	SeenAt     time.Time `json:"seen_at"`
	ReportedAt time.Time `json:"reported_at"`
	EndsAt     time.Time `json:"ends_at"`
}

// SignalKind is something an app can warn about.
type SignalKind struct {
	Kind  string `json:"kind"`
	About string `json:"description"`
}

func signalError(e error) error {
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF001":
			return ErrPersonMissing
		case "CF029":
			return ErrTooManySignals
		}
	}
	return staffError(e)
}

func (f Financial) SignalKinds(ctx context.Context, p identity.Principal) ([]SignalKind, error) {
	if !p.Allows("signal") {
		return nil, ErrForbidden
	}
	rows, e := f.Pool.Query(ctx, "select kind,about from cufs.signal_kinds order by kind")
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SignalKind])
}

// signals reads what this app reported: one by ID, or those about one of its people, the newest first.
func (f Financial) signals(ctx context.Context, tx pgx.Tx, app, id, person string, limit, offset int) (out []Signal, total int, e error) {
	rows, e := tx.Query(ctx, `select id::text,signal_id::text,person_id::text,kind,strength,reference,state,seen_at,reported_at,ends_at,total
 from cufs.app_signals($1,nullif($2,'')::uuid,nullif($3,'')::uuid,$4,$5)`, app, id, person, limit, offset)
	if e != nil {
		return nil, 0, e
	}
	defer rows.Close()
	out = []Signal{}
	for rows.Next() {
		var s Signal
		if e = rows.Scan(&s.ID, &s.SignalID, &s.PersonID, &s.Kind, &s.Strength, &s.Reference, &s.State, &s.SeenAt, &s.ReportedAt, &s.EndsAt, &total); e != nil {
			return nil, 0, e
		}
		out = append(out, s)
	}
	return out, total, rows.Err()
}
func (f Financial) signal(ctx context.Context, tx pgx.Tx, app, id string) (Signal, error) {
	out, _, e := f.signals(ctx, tx, app, id, "", 1, 0)
	if e == nil && len(out) == 0 {
		e = ErrNotFound
	}
	if e != nil {
		return Signal{}, e
	}
	return out[0], nil
}

// Signals lists what this app reported, about everybody or about one of its people.
func (f Financial) Signals(ctx context.Context, p identity.Principal, person string, limit, offset int) (out []Signal, total int, e error) {
	if !p.Allows("signal") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) (e error) {
		out, total, e = f.signals(ctx, tx, p.Subject, "", person, limit, offset)
		return e
	})
	return
}

// ReportSignal keeps a signed fraud signal of an app. The same one again gives the first answer. The caller has checked the signature.
func (f Financial) ReportSignal(ctx context.Context, p identity.Principal, in financial.Signal, body []byte, signature string) (out Signal, replay bool, e error) {
	if !p.Allows("signal") {
		return out, false, ErrForbidden
	}
	if in.Validate(time.Now()) != nil {
		return out, false, ErrInvalid
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, "select id::text,replay from cufs.report_signal($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)", p.Subject, in.ID, in.Person, in.Kind, in.Strength, in.Reference, in.SeenAt,
			string(body), Digest(string(body)), signature).Scan(&id, &replay)
		if e != nil {
			return signalError(e)
		}
		out, e = f.signal(ctx, tx, p.Subject, id)
		return e
	})
	return
}

// WithdrawSignal takes a signal back. One that is over already stays as it is. What it held still waits for a person.
func (f Financial) WithdrawSignal(ctx context.Context, p identity.Principal, in financial.SignalEnd, body []byte, signature string) (out Signal, e error) {
	if !p.Allows("signal") {
		return out, ErrForbidden
	}
	if in.Validate() != nil {
		return out, ErrInvalid
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, "select cufs.withdraw_signal($1,$2,$3,$4,$5)", p.Subject, in.ID, in.Reason, string(body), signature)
		if e != nil {
			return signalError(e)
		}
		out, e = f.signal(ctx, tx, p.Subject, in.ID)
		return e
	})
	return
}

// StaffSignal is a fraud signal as CosmicForge's compliance and auditors see it. PersonID is the same for one person in every app.
type StaffSignal struct {
	ID             string     `json:"id"`
	App            string     `json:"app"`
	AppName        string     `json:"app_name"`
	PersonID       string     `json:"person_id"`
	AppPersonID    string     `json:"app_person_id"`
	Kind           string     `json:"kind"`
	Strength       string     `json:"strength"`
	Reference      *string    `json:"reference"`
	State          string     `json:"state"`
	SeenAt         time.Time  `json:"seen_at"`
	ReportedAt     time.Time  `json:"reported_at"`
	EndsAt         time.Time  `json:"ends_at"`
	WithdrawReason *string    `json:"withdraw_reason"`
	AskedByID      *string    `json:"dismiss_asked_by_id"`
	AskedBy        *string    `json:"dismiss_asked_by"`
	DismissReason  *string    `json:"dismiss_reason"`
	DismissedBy    *string    `json:"dismissed_by"`
	OverAt         *time.Time `json:"over_at"`
	Total          int        `json:"-"`
}

var signalStates = []string{"", "active", "ended", "withdrawn", "dismissed"}

func (a Accounts) StaffSignals(ctx context.Context, session, state, person string, limit, offset int) ([]StaffSignal, int, error) {
	if !slices.Contains(signalStates, state) || (person != "" && !financial.ValidID(person)) {
		return nil, 0, ErrInvalid
	}
	out, e := staffRows[StaffSignal](ctx, a, `select id::text,app,app_name,person_id::text,app_person_id::text,kind,strength,reference,state,seen_at,reported_at,ends_at,withdraw_reason,
 dismiss_asked_by::text,dismiss_asked_name,dismiss_reason,dismissed_name,over_at,total from cufs.staff_signals($1,nullif($2,''),nullif($3,'')::uuid,$4,$5)`, Digest(session), state, person, limit, offset)
	if e != nil || len(out) == 0 {
		return out, 0, e
	}
	return out, out[0].Total, nil
}

// SignalActions end a wrong signal: one person asks to dismiss it, another one agrees or keeps it.
var SignalActions = []string{"dismiss", "agree", "keep"}

func (a Accounts) StaffSignalAct(ctx context.Context, session, id, action, reason string) error {
	if !slices.Contains(SignalActions, action) || !shortText(reason, 500) {
		return ErrInvalid
	}
	return a.staffDo(ctx, "select cufs.staff_signal_act($1,$2,$3,$4)", Digest(session), id, action, reason)
}

// CaseBasis is what a risk check knew when it answered. Signals are empty for whoever may not see them.
type CaseBasis struct {
	At      time.Time       `json:"at"`
	Said    string          `json:"said"`
	Rule    json.RawMessage `json:"rule"`
	Inputs  json.RawMessage `json:"inputs"`
	Signals json.RawMessage `json:"signals"`
}

func (a Accounts) StaffCaseBasis(ctx context.Context, session, shop, request string) ([]CaseBasis, error) {
	return staffRows[CaseBasis](ctx, a, "select at,said,rule,inputs,signals from cufs.staff_case_basis($1,$2,$3)", Digest(session), shop, request)
}

// SignalRuleNow is the rule of a kind that counts now.
type SignalRuleNow struct {
	Kind   string    `json:"kind"`
	ActsOn string    `json:"acts_on"`
	Days   int       `json:"days"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

func (m Merchants) SignalRules(ctx context.Context) ([]SignalRuleNow, error) {
	rows, e := m.Pool.Query(ctx, "select r.kind,r.acts_on,r.days,r.reason,r.created_at from cufs.signal_kinds k cross join lateral cufs.signal_rule(k.kind) r order by r.kind")
	if e != nil {
		return nil, failed("list signal rules", e)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SignalRuleNow])
}

// SetSignalRule replaces the rule of one kind, for every app and shop. Signals that are here already keep their end.
func (m Merchants) SetSignalRule(ctx context.Context, r financial.SignalRule, reason string) error {
	if e := r.Validate(); e != nil {
		return e
	}
	if !shortText(reason, 200) {
		return errors.New("a rule needs a reason of up to 200 characters")
	}
	_, e := m.Pool.Exec(ctx, "insert into cufs.signal_rules(kind,acts_on,days,reason) values($1,$2,$3,$4)", r.Kind, r.ActsOn, r.Days, reason)
	if isMissing(e) {
		return errors.New("no such kind; signal-rules lists them")
	}
	if e != nil {
		return failed("set the signal rule", e)
	}
	return nil
}
