package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	// ErrExpired means that a request waited too long and cannot be approved any more.
	ErrExpired = errors.New("the request has expired")
	// ErrExpiry means that the chosen time is over, or too far ahead.
	ErrExpiry = errors.New("expires_at must lie ahead")
)

// expiry checks the time that a request may wait, or chooses it. Payments have none.
func (f Financial) expiry(in *financial.CreateIntent) error {
	now := f.now()
	switch {
	case in.Kind == "payment":
	case in.ExpiresAt == nil:
		at := now.Add(financial.DefaultExpiry)
		in.ExpiresAt = &at
	case !in.ExpiresAt.After(now) || in.ExpiresAt.After(now.Add(financial.MaxExpiry)):
		return ErrExpiry
	}
	return nil
}

// over says whether the time of a request has passed, although the worker did not close it yet.
func (f Financial) over(i financial.Intent) bool {
	at, e := time.Parse(time.RFC3339, i.ExpiresAt)
	return e == nil && !at.After(f.now())
}

// closing checks who may cancel or change a request, and that it was not sent yet. The row stays locked.
// Steps of a plan end with their plan.
func (f Financial) closing(ctx context.Context, tx pgx.Tx, p identity.Principal, id string) (i financial.Intent, e error) {
	if i, e = get(ctx, tx, p.TenantID, id, true); e != nil {
		return
	}
	// A shop's server stops only what it may ask for: refunds and payouts.
	if i.Kind == "payment" || (p.Role == identity.KeyRole && i.Kind == "transfer" && i.Recipient == nil) {
		return i, ErrForbidden
	}
	return
}

// stop closes a request, whose money is free again, and tells the shop. next is the one that takes its place, if any.
func (f Financial) stop(ctx context.Context, tx pgx.Tx, p identity.Principal, id, reason string, next *string) error {
	var closed bool
	if e := tx.QueryRow(ctx, "select cufs.close_request($1,$2,$3,$4,$5)", p.TenantID, id, Actor(p), reason, next).Scan(&closed); e != nil {
		return e
	}
	if !closed {
		return ErrConflict
	}
	return f.Publisher.Publish(ctx, tx, events.Event{TenantID: p.TenantID, Mode: "sandbox", Type: "intent.failed", AggregateID: id, Version: 1})
}

// Cancel stops a refund or transfer that was not sent yet, before or after its approval. Whoever can ask for one or
// approve one may do it, because it only keeps money in the shop.
func (f Financial) Cancel(ctx context.Context, p identity.Principal, id, reason string) (out financial.Intent, e error) {
	may := p.Allows("create") || p.Allows("approve")
	if !may && !p.Allows("borrow") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		i, e := f.closing(ctx, tx, p, id)
		if e != nil {
			return e
		}
		if !may && i.CreatedBy != Actor(p) { // whoever asked with a lent permission may stop it, and nothing else
			return ErrForbidden
		}
		if i.Closed == "cancelled" {
			var same bool
			if e = tx.QueryRow(ctx, "select actor=$3 and reason=$4 from cufs.request_closings where tenant_id=$1 and mode='sandbox' and intent_id=$2", p.TenantID, id, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			out = i
			return nil
		}
		if e = f.stop(ctx, tx, p, id, reason, nil); e != nil {
			return e
		}
		out, e = get(ctx, tx, p.TenantID, id, false)
		return e
	})
	return
}

// Change closes a request and asks for a new one in its place, which needs an approval of its own. Both happen or none.
// The same key and change again give the same new request.
func (f Financial) Change(ctx context.Context, p identity.Principal, id string, in financial.Change, key string) (out financial.Intent, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	if in.Validate() != nil {
		return out, false, ErrInvalid
	}
	hash := fingerprint(struct {
		ID     string
		Change financial.Change
	}{id, in})
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var next string
		e := tx.QueryRow(ctx, `insert into cufs.idempotency(tenant_id,mode,actor,operation,key,request_hash,resource_id)
    values($1,'sandbox',$2,'change_intent',$3,$4,gen_random_uuid()) on conflict do nothing returning resource_id::text`, p.TenantID, Actor(p), key, hash).Scan(&next)
		if errors.Is(e, pgx.ErrNoRows) {
			var old string
			if e = tx.QueryRow(ctx, "select request_hash,resource_id::text from cufs.idempotency where tenant_id=$1 and mode='sandbox' and actor=$2 and operation='change_intent' and key=$3", p.TenantID, Actor(p), key).Scan(&old, &next); e != nil {
				return e
			}
			if old != hash {
				return ErrConflict
			}
			replay = true
			out, e = get(ctx, tx, p.TenantID, next, false)
			return e
		}
		if e != nil {
			return e
		}
		i, e := f.closing(ctx, tx, p, id)
		if e != nil {
			return e
		}
		if i.State != financial.ApprovalPending && i.State != financial.Approved || i.BatchID != "" {
			return ErrConflict // a payout of a batch belongs to what was approved together
		}
		if f.over(i) {
			return ErrExpired
		}
		n := in.Request(i)
		if n.Validate() != nil || (i.Recipient == nil) != (n.RecipientID == "") {
			return ErrInvalid
		}
		if e = f.expiry(&n); e != nil {
			return e
		}
		if e = f.stop(ctx, tx, p, id, in.ChangeReason, &next); e != nil {
			return e
		}
		if _, e = f.request(ctx, tx, p.TenantID, Actor(p), p.Role, next, n, nil); e != nil {
			return e
		}
		if out, e = get(ctx, tx, p.TenantID, next, false); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "intent.created", next)
	})
	return
}
