package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Plan is a group of steps that belong together. Its states: approval_pending, rejected, running, succeeded; or, after a step
// failed, undoing and then undone or needs_attention (something could not be undone).
type Plan struct {
	ID             string          `json:"id"`
	Reference      string          `json:"reference"`
	Reason         string          `json:"reason"`
	State          string          `json:"state"`
	CreatedBy      string          `json:"created_by"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	DecisionReason *string         `json:"decision_reason"`
	DecidedAt      *time.Time      `json:"decided_at"`
	Steps          json.RawMessage `json:"steps"`
	// Approvals says how many people must approve, and how many did, while more than one is needed.
	Approvals *financial.Approvals `json:"approvals,omitempty"`
}

const plans = `select p.id::text,p.reference,p.reason,p.state,p.maker,p.created_at,p.updated_at,p.decision_reason,p.decided_at,
  (select jsonb_agg(jsonb_strip_nulls(jsonb_build_object('step',s.step,'type',s.kind,'state',s.state,'amount_minor',s.amount_minor,'payment_id',s.payment_id,'recipient_id',s.recipient_id,
    'from_shares',nullif(s.from_shares,false),'shares',s.shares,'entry_id',s.posting_id,'intent_id',s.intent_id,'undo_failure',s.undo_failure,
    'failure_reason',(select x.failure from cufs.executions x where (x.tenant_id,x.mode,x.intent_id)=(s.tenant_id,s.mode,s.intent_id)))) order by s.step)
   from cufs.plan_steps s where (s.tenant_id,s.mode,s.plan_id)=(p.tenant_id,p.mode,p.id)),case p.state when 'approval_pending' then cufs.approvals_of(p.tenant_id,'plan',p.id) end from cufs.plans p where p.tenant_id=$1 and p.mode='sandbox'`

func readPlans(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Plan, error) {
	rows, e := tx.Query(ctx, plans+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]Plan{}, rows, pgx.RowToStructByPos[Plan])
}

// Plans lists them, the newest first. An empty state matches all.
func (f Financial) Plans(ctx context.Context, p identity.Principal, state string, limit, offset int) (out []Plan, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.plans where tenant_id=$1 and mode='sandbox' and ($2='' or state=$2)", p.TenantID, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readPlans(ctx, tx, " and ($2='' or p.state=$2) order by p.created_at desc,p.id desc limit $3 offset $4", p.TenantID, state, limit, offset)
		return e
	})
	return
}

func (f Financial) Plan(ctx context.Context, p identity.Principal, id string) (out Plan, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		return one(&out)(readPlans(ctx, tx, " and p.id=$2", p.TenantID, id))
	})
	return
}

// CreatePlan writes a plan down and checks that all of it could be done now. It holds no money until it is approved.
// The same key and request again give the same plan.
func (f Financial) CreatePlan(ctx context.Context, p identity.Principal, in financial.NewPlan, key string) (out Plan, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	if in.Validate() != nil {
		return out, false, ErrInvalid
	}
	hash := fingerprint(in)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var id, old string
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.plans where tenant_id=$1 and mode='sandbox' and maker=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return one(&out)(readPlans(ctx, tx, " and p.id=$2", p.TenantID, id))
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if e = tx.QueryRow(ctx, "select gen_random_uuid()::text").Scan(&id); e != nil {
			return e
		}
		if e = f.rehearse(ctx, tx, p.TenantID, Actor(p), p.Role, id, in.Reason, in.Steps); e != nil {
			return e
		}
		reference := in.Reference
		if reference == "" {
			reference = "PLN-" + strings.ToUpper(strings.ReplaceAll(id, "-", ""))
		}
		_, e = tx.Exec(ctx, "insert into cufs.plans(tenant_id,mode,id,reference,reason,maker,maker_role,request_key,request_hash) values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8)", p.TenantID, id, reference, in.Reason, Actor(p), p.Role, key, hash)
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		for i, s := range in.Steps {
			amount, shares := s.AmountMinor, []byte(nil)
			if s.Type == "split" {
				amount, _ = financial.CheckShares(s.Shares)
				shares, _ = json.Marshal(s.Shares)
			}
			if _, e = tx.Exec(ctx, `insert into cufs.plan_steps(tenant_id,mode,plan_id,step,kind,amount_minor,payment_id,recipient_id,from_shares,shares)
     values($1,'sandbox',$2,$3,$4,$5,nullif($6,'')::uuid,nullif($7,'')::uuid,$8,$9)`, p.TenantID, id, i+1, s.Type, amount, s.PaymentID, s.RecipientID, s.FromShares, shares); e != nil {
				return e
			}
		}
		if e = one(&out)(readPlans(ctx, tx, " and p.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "plan.created", id)
	})
	return
}

// rehearse does every step and takes it all back, so that a plan which cannot work is refused before anybody approves it.
func (f Financial) rehearse(ctx context.Context, tx pgx.Tx, tenant, maker, role, plan, reason string, steps []financial.PlanStep) error {
	stage, e := tx.Begin(ctx)
	if e != nil {
		return e
	}
	_, e = f.prepare(ctx, stage, tenant, maker, role, plan, reason, steps)
	if back := stage.Rollback(ctx); e == nil {
		e = back
	}
	return e
}

// prepare posts the splits and asks for the payouts and the refund, which holds their money. It gives the number of the
// entry or request of each step. Together, or not at all: the caller holds the payoutLock.
func (f Financial) prepare(ctx context.Context, tx pgx.Tx, tenant, maker, role, plan, reason string, steps []financial.PlanStep) (made []string, e error) {
	made = make([]string, len(steps))
	for i, s := range steps {
		if s.Type == "split" {
			total, e := financial.CheckShares(s.Shares)
			if e != nil {
				return nil, ErrInvalid
			}
			if made[i], e = f.share(ctx, tx, tenant, maker, s.PaymentID, s.Shares, total, "plan-"+plan+"-"+strconv.Itoa(i+1), fingerprint(s)); e != nil {
				return nil, e
			}
			continue
		}
		if e = tx.QueryRow(ctx, "select gen_random_uuid()::text").Scan(&made[i]); e != nil {
			return nil, e
		}
		if _, e = f.request(ctx, tx, tenant, maker, role, made[i], s.Request(reason), nil); e != nil {
			return nil, e
		}
	}
	return made, nil
}

// DecidePlan approves or rejects a plan. An approval covers every step, and undoing them. From then on the money of all steps
// is held, so a plan never stops halfway for want of money. The worker carries out the payouts and the refund, one after the other.
func (f Financial) DecidePlan(ctx context.Context, p identity.Principal, id, decision, reason string) (out Plan, e error) {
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
		var q Plan
		if e := one(&q)(readPlans(ctx, tx, " and p.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		owner := p.Role == "owner"
		if q.CreatedBy == Actor(p) && !owner {
			return ErrForbidden
		}
		if q.State != financial.ApprovalPending {
			var same bool
			if e := tx.QueryRow(ctx, "select (state='rejected')=($3='rejected') and checker=$4 and decision_reason=$5 from cufs.plans where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			out = q
			return nil
		}
		state := financial.Rejected
		if decision == financial.Approved {
			state = "running"
		}
		needed := 1
		if decision == financial.Approved {
			last, n, e := f.approves(ctx, tx, p, "plan", id, reason)
			if e != nil {
				return e
			}
			if needed = n; !last {
				return one(&out)(readPlans(ctx, tx, " and p.id=$2", p.TenantID, id))
			}
		}
		if _, e := tx.Exec(ctx, "update cufs.plans set state=$3,checker=$4,by_owner=$5,decision_reason=$6,decided_at=now(),updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, state, Actor(p), owner, reason); e != nil {
			return e
		}
		event := "plan." + decision
		if decision == financial.Approved {
			sent, e := f.start(ctx, tx, p, q, reason, owner, needed)
			if e != nil {
				return e
			}
			if sent == 0 { // splits only: everything has happened already
				if _, e = tx.Exec(ctx, "update cufs.plans set state='succeeded',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id); e != nil {
					return e
				}
				event = "plan.succeeded"
			}
		}
		if e := one(&out)(readPlans(ctx, tx, " and p.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, event, id)
	})
	return
}

// start makes every step of an approved plan ready, and gives how many of them the worker has to send.
func (f Financial) start(ctx context.Context, tx pgx.Tx, p identity.Principal, q Plan, reason string, owner bool, approvers int) (sent int, e error) {
	var steps []financial.PlanStep
	if e = json.Unmarshal(q.Steps, &steps); e != nil {
		return 0, e
	}
	var role string
	if e = tx.QueryRow(ctx, "select coalesce(maker_role,'') from cufs.plans where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, q.ID).Scan(&role); e != nil {
		return 0, e
	}
	made, e := f.prepare(ctx, tx, p.TenantID, q.CreatedBy, role, q.ID, q.Reason, steps)
	if e != nil {
		return 0, e
	}
	for i, s := range steps {
		column, state := "posting_id", "done"
		if s.Type != "split" {
			column, state = "intent_id", "waiting"
			if sent++; sent == 1 {
				state = "running"
			}
			if _, e = tx.Exec(ctx, "insert into cufs.approvals(tenant_id,mode,intent_id,maker,checker,decision,reason,by_owner,approvers) values($1,'sandbox',$2,$3,$4,'approved',$5,$6,$7)", p.TenantID, made[i], q.CreatedBy, Actor(p), reason, owner, approvers); e != nil {
				return 0, e
			}
			if _, e = tx.Exec(ctx, "update cufs.intents set state='approved',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, made[i]); e != nil {
				return 0, e
			}
			// Written down, but not told: the plan itself is what people and shops hear about.
			if _, e = tx.Exec(ctx, "insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) values($1,'sandbox',$2,'intent.approved',$3)", p.TenantID, Actor(p), made[i]); e != nil {
				return 0, e
			}
		}
		if _, e = tx.Exec(ctx, "update cufs.plan_steps set state=$4,"+column+"=$5 where tenant_id=$1 and mode='sandbox' and plan_id=$2 and step=$3", p.TenantID, q.ID, i+1, state, made[i]); e != nil {
			return 0, e
		}
	}
	return sent, nil
}
