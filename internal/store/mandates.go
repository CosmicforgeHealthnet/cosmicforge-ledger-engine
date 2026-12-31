package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrMandateMissing  = errors.New("no such lent permission")
	ErrMandateMember   = errors.New("nobody of the team to lend to")
	ErrMandateNeedMore = errors.New("lent permission does not count where more than one person must approve")
)

// MandateError says why a lent permission does not cover something: revoked, ended, not_started, other_action, other_recipient,
// amount or total.
type MandateError struct{ Why string }

func (e MandateError) Error() string { return "the lent permission does not cover it: " + e.Why }

// Mandate is a permission that an owner lent to somebody of the team.
type Mandate struct {
	ID          string    `json:"id"`
	MemberID    string    `json:"member_id"`
	MemberEmail string    `json:"member_email,omitempty"`
	Holder      string    `json:"held_by"`
	Giver       string    `json:"given_by"`
	Action      string    `json:"action"`
	Kind        string    `json:"kind"`
	Purpose     string    `json:"purpose"`
	MaxMinor    int64     `json:"max_minor"`
	TotalMinor  int64     `json:"total_minor"`
	UsedMinor   int64     `json:"used_minor"`
	RecipientID string    `json:"recipient_id,omitempty"`
	StartsAt    time.Time `json:"starts_at"`
	EndsAt      time.Time `json:"ends_at"`
	CreatedAt   time.Time `json:"created_at"`
	// State is waiting, active, ended or revoked.
	State        string     `json:"state"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	RevokedBy    string     `json:"revoked_by,omitempty"`
	RevokeReason string     `json:"revoke_reason,omitempty"`
}

const mandateState = "case when m.revoked_at is not null then 'revoked' when m.ends_at<=now() then 'ended' when m.starts_at>now() then 'waiting' else 'active' end"

// Owners and auditors see every lent permission of the shop, everybody else what was lent to them.
func (f Financial) readMandates(ctx context.Context, tx pgx.Tx, p identity.Principal, where string, args ...any) ([]Mandate, error) {
	rows, e := tx.Query(ctx, `select m.id::text,m.member,coalesce(case when $3 then cufs.member_email(m.member) end,''),m.holder,m.giver,m.action,m.kind,m.purpose,m.max_minor,m.total_minor,cufs.mandate_used(m.tenant_id,m.id,null),
   coalesce(m.recipient_id::text,''),m.starts_at,m.ends_at,m.created_at,`+mandateState+`,m.revoked_at,coalesce(m.revoked_by,''),coalesce(m.revoke_reason,'')
   from cufs.mandates m where m.tenant_id=$1 and m.mode='sandbox' and ($2='' or m.holder=$2)`+where, append([]any{p.TenantID, sees(p), p.Role == "owner"}, args...)...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]Mandate{}, rows, pgx.RowToStructByPos[Mandate])
}

// sees is whose lent permissions somebody may read; empty for all.
func sees(p identity.Principal) string {
	if p.Role == "owner" || p.Role == "auditor" {
		return ""
	}
	return Actor(p)
}

// Mandates lists them, the newest first. An empty state matches all.
func (f Financial) Mandates(ctx context.Context, p identity.Principal, state string, limit, offset int) (out []Mandate, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.mandates m where m.tenant_id=$1 and m.mode='sandbox' and ($2='' or m.holder=$2) and ($3='' or "+mandateState+"=$3)", p.TenantID, sees(p), state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = f.readMandates(ctx, tx, p, " and ($4='' or "+mandateState+"=$4) order by m.created_at desc,m.id desc limit $5 offset $6", state, limit, offset)
		return e
	})
	return
}

func (f Financial) Mandate(ctx context.Context, p identity.Principal, id string) (out Mandate, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { return one(&out)(f.readMandates(ctx, tx, p, " and m.id=$4", id)) })
	return
}

// Lend gives a permission. Only an owner lends, and never to another owner, who has every permission already.
func (f Financial) Lend(ctx context.Context, p identity.Principal, in financial.NewMandate, key string) (out Mandate, replay bool, e error) {
	if !p.Allows("team") {
		return out, false, ErrForbidden
	}
	hash := fingerprint(in)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// Two requests with one key take turns.
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		read := func(id string) error { return one(&out)(f.readMandates(ctx, tx, p, " and m.id=$4", id)) }
		var id, old string
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.mandates where tenant_id=$1 and mode='sandbox' and giver=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return read(id)
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if in.Validate(time.Now()) != nil {
			return ErrInvalid
		}
		if e = activeRecipient(ctx, tx, p.TenantID, in.RecipientID); e != nil {
			return e
		}
		e = tx.QueryRow(ctx, `insert into cufs.mandates(tenant_id,mode,action,kind,purpose,member,giver,max_minor,total_minor,recipient_id,starts_at,ends_at,request_key,request_hash)
    values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,nullif($9,'')::uuid,coalesce($10,now()),$11,$12,$13) returning id::text`,
			p.TenantID, in.Action, in.Kind, in.Purpose, in.MemberID, Actor(p), in.MaxMinor, in.TotalMinor, in.RecipientID, in.StartsAt, in.EndsAt, key, hash).Scan(&id)
		var pg *pgconn.PgError
		if errors.As(e, &pg) && pg.ConstraintName == "mandates_member" {
			return ErrMandateMember
		}
		if e != nil {
			return e
		}
		if e = read(id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "mandate.given", id)
	})
	return
}

// TakeBack ends a lent permission at once, also for what was asked for or approved with it and not sent yet. Every owner may,
// and whoever holds it may give it back.
func (f Financial) TakeBack(ctx context.Context, p identity.Principal, id, reason string) (out Mandate, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil { // nothing is asked for or approved with it meanwhile
			return e
		}
		read := func() error { return one(&out)(f.readMandates(ctx, tx, p, " and m.id=$4", id)) }
		if e := read(); e != nil {
			return e
		}
		if p.Role != "owner" && out.Holder != Actor(p) {
			return ErrForbidden
		}
		if out.State == "revoked" && out.RevokedBy == Actor(p) && out.RevokeReason == reason {
			return nil
		}
		if out.State == "revoked" || out.State == "ended" {
			return ErrConflict
		}
		if _, e := tx.Exec(ctx, "update cufs.mandates set revoked_at=now(),revoked_by=$3,revoke_reason=$4 where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, Actor(p), reason); e != nil {
			return e
		}
		if e := read(); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "mandate.revoked", id)
	})
	return
}

// covered checks a use of a lent permission. actor is who uses it, and intent the request, which does not count against itself.
// The caller holds the payoutLock.
func covered(ctx context.Context, tx pgx.Tx, tenant, mandate, actor, action, kind string, amount *int64, recipient, intent string) error {
	if mandate == "" {
		return nil
	}
	var why *string
	if e := tx.QueryRow(ctx, "select cufs.mandate_stops($1,$2,$3,$4,$5,$6,nullif($7,'')::uuid,$8)", tenant, mandate, actor, action, kind, amount, recipient, intent).Scan(&why); e != nil || why == nil {
		return e
	}
	if *why == "missing" {
		return ErrMandateMissing
	}
	return MandateError{*why}
}
