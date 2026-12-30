package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// ErrSendAt means that the moment to send a batch is over, or too far ahead.
var ErrSendAt = errors.New("send_at must lie ahead")

// ItemError says which payout of a batch is the problem, starting at 1.
type ItemError struct {
	Item int
	Err  error
}

func (e ItemError) Error() string { return e.Err.Error() }
func (e ItemError) Unwrap() error { return e.Err }

// Batch is a group of payouts that were asked for together. Its states: approval_pending, rejected, approved, and then
// finished (every payout has its result) or cancelled (what was not sent yet never will be).
type Batch struct {
	ID             string     `json:"id"`
	Reference      string     `json:"reference"`
	Reason         string     `json:"reason"`
	State          string     `json:"state"`
	Payouts        int        `json:"payouts"`
	AmountMinor    int64      `json:"amount_minor"`
	SendAt         *time.Time `json:"send_at"`
	Succeeded      int        `json:"succeeded"`
	SucceededMinor int64      `json:"succeeded_minor"`
	Failed         int        `json:"failed"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	DecisionReason *string    `json:"decision_reason"`
	DecidedAt      *time.Time `json:"decided_at"`
	CancelReason   *string    `json:"cancel_reason"`
	// Approvals says how many people must approve, and how many did, while more than one is needed.
	Approvals *financial.Approvals `json:"approvals,omitempty"`
	// Items are the payouts, only when one batch is asked for.
	Items json.RawMessage `json:"items,omitempty"`
}

// readBatches gives them without their payouts. $1 is the shop.
func readBatches(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Batch, error) {
	rows, e := tx.Query(ctx, `select b.id::text,b.reference,b.reason,b.state,b.payouts,b.amount_minor,b.send_at,n.succeeded,n.succeeded_minor,n.failed,b.maker,b.created_at,b.updated_at,b.decision_reason,b.decided_at,b.cancel_reason,case b.state when 'approval_pending' then cufs.approvals_of(b.tenant_id,'batch',b.id) end
   from cufs.payout_batches b cross join lateral (select count(*) filter (where i.state='succeeded') as succeeded,coalesce(sum(i.amount_minor) filter (where i.state='succeeded'),0)::bigint as succeeded_minor,count(*) filter (where i.state='failed') as failed
    from cufs.payout_batch_items s join cufs.intents i on (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id) where (s.tenant_id,s.mode,s.batch_id)=(b.tenant_id,b.mode,b.id)) n
   where b.tenant_id=$1 and b.mode='sandbox'`+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]Batch{}, rows, func(row pgx.CollectableRow) (b Batch, e error) {
		e = row.Scan(&b.ID, &b.Reference, &b.Reason, &b.State, &b.Payouts, &b.AmountMinor, &b.SendAt, &b.Succeeded, &b.SucceededMinor, &b.Failed, &b.CreatedBy, &b.CreatedAt, &b.UpdatedAt, &b.DecisionReason, &b.DecidedAt, &b.CancelReason, &b.Approvals)
		return
	})
}

// readBatch gives one with its payouts.
func readBatch(ctx context.Context, tx pgx.Tx, tenant, id string) (out Batch, e error) {
	if e = one(&out)(readBatches(ctx, tx, " and b.id=$2", tenant, id)); e != nil {
		return
	}
	e = tx.QueryRow(ctx, `select jsonb_agg(jsonb_strip_nulls(jsonb_build_object('item',s.item,'recipient_id',s.recipient_id,'account_name',r.holder,'amount_minor',s.amount_minor,'from_shares',nullif(s.from_shares,false),
    'reference',coalesce(i.reference,s.reference),'payout_id',s.intent_id,'state',i.state,'failure_reason',x.failure)) order by s.item)
   from cufs.payout_batch_items s join cufs.recipients r on (r.tenant_id,r.mode,r.id)=(s.tenant_id,s.mode,s.recipient_id) left join cufs.intents i on (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.intent_id)
   left join cufs.executions x on (x.tenant_id,x.mode,x.intent_id)=(s.tenant_id,s.mode,s.intent_id) where s.tenant_id=$1 and s.mode='sandbox' and s.batch_id=$2`, tenant, id).Scan(&out.Items)
	return
}

// Batches lists them, the newest first. An empty state matches all.
func (f Financial) Batches(ctx context.Context, p identity.Principal, state string, limit, offset int) (out []Batch, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.payout_batches where tenant_id=$1 and mode='sandbox' and ($2='' or state=$2)", p.TenantID, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readBatches(ctx, tx, " and ($2='' or b.state=$2) order by b.created_at desc,b.id desc limit $3 offset $4", p.TenantID, state, limit, offset)
		return e
	})
	return
}

func (f Financial) Batch(ctx context.Context, p identity.Principal, id string) (out Batch, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) (e error) { out, e = readBatch(ctx, tx, p.TenantID, id); return })
	return
}

// CreateBatch writes a batch down and checks that all of it could be paid now. It holds no money until it is approved.
// The same key and request again give the same batch.
func (f Financial) CreateBatch(ctx context.Context, p identity.Principal, in financial.NewBatch, key string) (out Batch, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	if item, e := in.Validate(); e != nil {
		return out, false, ItemError{item, ErrInvalid}
	}
	hash := fingerprint(in)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var id, old string
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.payout_batches where tenant_id=$1 and mode='sandbox' and maker=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			out, e = readBatch(ctx, tx, p.TenantID, id)
			return e
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if !in.CanSendAt(f.now()) {
			return ErrSendAt
		}
		if e = tx.QueryRow(ctx, "select gen_random_uuid()::text").Scan(&id); e != nil {
			return e
		}
		// Ask for everything and take it all back, so that a batch which cannot work is refused before anybody approves it.
		stage, e := tx.Begin(ctx)
		if e != nil {
			return e
		}
		_, e = f.askForAll(ctx, stage, p.TenantID, Actor(p), p.Role, in.Reason, in.Payouts)
		if back := stage.Rollback(ctx); e == nil {
			e = back
		}
		if e != nil {
			return e
		}
		reference := in.Reference
		if reference == "" {
			reference = "BAT-" + strings.ToUpper(strings.ReplaceAll(id, "-", ""))
		}
		var total int64
		for _, x := range in.Payouts {
			total += x.AmountMinor
		}
		_, e = tx.Exec(ctx, "insert into cufs.payout_batches(tenant_id,mode,id,reference,reason,payouts,amount_minor,send_at,maker,maker_role,request_key,request_hash) values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)",
			p.TenantID, id, reference, in.Reason, len(in.Payouts), total, in.SendAt, Actor(p), p.Role, key, hash)
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		items, _ := json.Marshal(in.Payouts)
		if _, e = tx.Exec(ctx, `insert into cufs.payout_batch_items(tenant_id,mode,batch_id,item,recipient_id,amount_minor,from_shares,reference)
    select $1,'sandbox',$2,x.n,(x.v->>'recipient_id')::uuid,(x.v->>'amount_minor')::bigint,coalesce((x.v->>'from_shares')::boolean,false),x.v->>'reference' from jsonb_array_elements($3::jsonb) with ordinality x(v,n)`, p.TenantID, id, items); e != nil {
			return e
		}
		if out, e = readBatch(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "batch.created", id)
	})
	return
}

// askForAll makes a request for each payout, which holds its money. The caller holds the payoutLock.
func (f Financial) askForAll(ctx context.Context, tx pgx.Tx, tenant, maker, role, reason string, payouts []financial.BatchPayout) ([]string, error) {
	rows, e := tx.Query(ctx, "select gen_random_uuid()::text from generate_series(1,$1)", len(payouts))
	if e != nil {
		return nil, e
	}
	made, e := pgx.CollectRows(rows, pgx.RowTo[string])
	if e != nil {
		return nil, e
	}
	left := purse{}
	for i, x := range payouts {
		if _, e = f.request(ctx, tx, tenant, maker, role, made[i], x.Request(reason), left); e != nil {
			return nil, ItemError{i + 1, e}
		}
	}
	return made, nil
}

// DecideBatch approves or rejects a batch. From the approval on, the money of every payout is held until it is sent.
func (f Financial) DecideBatch(ctx context.Context, p identity.Principal, id, decision, reason string) (out Batch, e error) {
	if !p.Allows("approve") {
		return out, ErrForbidden
	}
	if decision != financial.Approved && decision != financial.Rejected {
		return out, ErrConflict
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		b, e := readBatch(ctx, tx, p.TenantID, id)
		if e != nil {
			return e
		}
		owner := p.Role == "owner"
		if b.CreatedBy == Actor(p) && !owner {
			return ErrForbidden
		}
		if b.State != financial.ApprovalPending {
			var same bool
			if e := tx.QueryRow(ctx, "select (state='rejected')=($3='rejected') and checker is not distinct from $4 and decision_reason is not distinct from $5 from cufs.payout_batches where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			out = b
			return nil
		}
		needed := 1
		if decision == financial.Approved {
			var last bool
			if last, needed, e = f.approves(ctx, tx, p, "batch", id, reason); e != nil {
				return e
			}
			if !last {
				out, e = readBatch(ctx, tx, p.TenantID, id)
				return e
			}
		}
		var role string
		if e = tx.QueryRow(ctx, "update cufs.payout_batches set state=$3,checker=$4,by_owner=$5,decision_reason=$6,decided_at=now(),updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 returning coalesce(maker_role,'')", p.TenantID, id, decision, Actor(p), owner, reason).Scan(&role); e != nil {
			return e
		}
		if decision == financial.Approved {
			var payouts []financial.BatchPayout
			if e = json.Unmarshal(b.Items, &payouts); e != nil {
				return e
			}
			made, e := f.askForAll(ctx, tx, p.TenantID, b.CreatedBy, role, b.Reason, payouts)
			if e != nil {
				return e
			}
			for _, step := range []struct {
				sql  string
				args []any
			}{
				{"insert into cufs.approvals(tenant_id,mode,intent_id,maker,checker,decision,reason,by_owner,approvers) select $1,'sandbox',x::uuid,$3,$4,'approved',$5,$6,$7 from unnest($2::text[]) x", []any{b.CreatedBy, Actor(p), reason, owner, needed}},
				{"update cufs.intents set state='approved',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=any($2::text[]::uuid[])", nil},
				// Written down, but not told: the batch itself is what people hear about.
				{"insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) select $1,'sandbox',$3,'intent.approved',x::uuid from unnest($2::text[]) x", []any{Actor(p)}},
				{"update cufs.payout_batch_items s set intent_id=x.id::uuid from unnest($2::text[]) with ordinality x(id,n) where s.tenant_id=$1 and s.mode='sandbox' and s.batch_id=$3 and s.item=x.n", []any{id}},
			} {
				if _, e = tx.Exec(ctx, step.sql, append([]any{p.TenantID, made}, step.args...)...); e != nil {
					return e
				}
			}
		}
		if out, e = readBatch(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "batch."+decision, id)
	})
	return
}

// CancelBatch stops everything that was not sent yet. Whoever can ask for payouts or approve them may do it, because it
// only keeps money in the shop. A batch of which nothing can be stopped any more is a conflict.
func (f Financial) CancelBatch(ctx context.Context, p identity.Principal, id, reason string) (out Batch, e error) {
	if !p.Allows("create") && !p.Allows("approve") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		b, e := readBatch(ctx, tx, p.TenantID, id)
		if e != nil {
			return e
		}
		if b.State == "cancelled" {
			var same bool
			if e := tx.QueryRow(ctx, "select cancelled_by=$3 and cancel_reason=$4 from cufs.payout_batches where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			out = b
			return nil
		}
		if b.State != financial.ApprovalPending && b.State != financial.Approved {
			return ErrConflict
		}
		rows, e := tx.Query(ctx, "select x::text from cufs.cancel_batch($1,$2,$3,$4) x", p.TenantID, id, Actor(p), reason)
		if e != nil {
			return e
		}
		stopped, e := pgx.CollectRows(rows, pgx.RowTo[string])
		if e != nil {
			return e
		}
		if b.State == financial.Approved && len(stopped) == 0 {
			return ErrConflict
		}
		for _, x := range stopped { // the shop's server hears about each payout
			if e = f.event(ctx, tx, p, "intent.failed", x); e != nil {
				return e
			}
		}
		if out, e = readBatch(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "batch.cancelled", id)
	})
	return
}
