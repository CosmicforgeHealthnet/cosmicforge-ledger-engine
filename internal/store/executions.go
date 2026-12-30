package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Executions carries approved refunds and transfers to their result. It is the worker's side of the ledger: the
// worker cannot write to any financial table, only call the database functions behind these methods.
type Executions struct {
	Pool *pgxpool.Pool
	// Queue tells the rest of CUFS about an event that a function wrote, in the same transaction.
	Queue func(context.Context, pgx.Tx, events.Event) error
}

// Execution is one request that is taken for one try.
type Execution struct {
	Request  provider.Request
	Attempts int
	// Wait is above zero when it was not taken: somebody else is at it, or it is too early to ask again.
	Wait time.Duration
}

// Begin takes a request for one try, and keeps others away for the lease. ErrNotFound: there is nothing left to do.
//
// Permission is checked again first, then the risk. If the money may not leave, the request fails, and nothing is left to do.
// What the risk check holds is not taken; Wait says when to look again.
func (x Executions) Begin(ctx context.Context, tenant, intent string, lease time.Duration) (out Execution, e error) {
	stopped := false
	e = Scoped(ctx, x.Pool, tenant, func(tx pgx.Tx) error {
		var failed *string
		if e := tx.QueryRow(ctx, "select cufs.recheck_execution($1,$2)::text", tenant, intent).Scan(&failed); e != nil {
			return e
		}
		if stopped = failed != nil; stopped {
			return x.tell(ctx, tx, tenant, intent, "intent.failed", failed)
		}
		var risk string
		var hold int
		if e := tx.QueryRow(ctx, "select outcome,wait_seconds,event::text from cufs.check_risk($1,$2)", tenant, intent).Scan(&risk, &hold, &failed); e != nil {
			return e
		}
		if stopped = risk == "stop"; stopped {
			return x.tell(ctx, tx, tenant, intent, "intent.failed", failed)
		}
		if risk != "allow" {
			out.Wait = time.Duration(hold) * time.Second
			return nil
		}
		var payment, recipient, event *string
		var wait int
		r := provider.Request{ShopID: tenant, IntentID: intent, IdempotencyKey: intent}
		e := tx.QueryRow(ctx, "select kind,amount_minor,currency,payment_id::text,recipient_id::text,attempts,wait_seconds,event::text from cufs.begin_execution($1,$2,$3)", tenant, intent, lease).
			Scan(&r.Capability, &r.AmountMinor, &r.Currency, &payment, &recipient, &out.Attempts, &wait, &event)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if e != nil {
			return e
		}
		if payment != nil {
			r.PaymentID = *payment
		}
		if recipient != nil {
			r.RecipientID = *recipient
		}
		out.Request, out.Wait = r, time.Duration(wait)*time.Second
		return x.tell(ctx, tx, tenant, intent, "intent.processing", event)
	})
	if e == nil && stopped {
		e = ErrNotFound
	}
	return
}

// Delay leaves the request processing, with its money held, until the wait is over.
func (x Executions) Delay(ctx context.Context, tenant, intent string, wait time.Duration) error {
	_, e := x.Pool.Exec(ctx, "select cufs.delay_execution($1,$2,$3)", tenant, intent, wait)
	return e
}

// Finish writes down a final answer: the state, the ledger entry, the evidence and the event, all or none.
// The same answer may come twice; the second one changes nothing.
func (x Executions) Finish(ctx context.Context, tenant, intent string, answer provider.Evidence) error {
	if !answer.Final() {
		return ErrConflict
	}
	return Scoped(ctx, x.Pool, tenant, func(tx pgx.Tx) error {
		var event *string
		if e := tx.QueryRow(ctx, "select cufs.finish_execution($1,$2,$3,$4,$5,$6)::text", tenant, intent, string(answer.Outcome), answer.Provider, answer.Reference, answer.Reason).Scan(&event); e != nil {
			return e
		}
		return x.tell(ctx, tx, tenant, intent, "intent."+string(answer.Outcome), event)
	})
}

// Expire closes requests of every shop that were not sent in time, and tells about them.
func (x Executions) Expire(ctx context.Context, limit int) error {
	return pgx.BeginFunc(ctx, x.Pool, func(tx pgx.Tx) error {
		type over struct{ TenantID, IntentID, EventID string }
		rows, e := tx.Query(ctx, "select tenant::text,intent::text,event::text from cufs.expire_requests($1)", limit)
		if e != nil {
			return e
		}
		all, e := pgx.CollectRows(rows, pgx.RowToStructByPos[over])
		for _, o := range all {
			if e == nil {
				e = x.tell(ctx, tx, o.TenantID, o.IntentID, "intent.failed", &o.EventID)
			}
		}
		return e
	})
}

// Stalled is a request that no job seems to be working on.
type Stalled struct{ TenantID, IntentID string }

func (x Executions) Stalled(ctx context.Context, age time.Duration, limit int) ([]Stalled, error) {
	rows, e := x.Pool.Query(ctx, "select tenant::text,intent::text from cufs.stalled_executions($1,$2)", age, limit)
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Stalled])
}

func (x Executions) tell(ctx context.Context, tx pgx.Tx, tenant, intent, typ string, id *string) error {
	if id == nil {
		return nil
	}
	return x.Queue(ctx, tx, events.Event{ID: *id, TenantID: tenant, Mode: "sandbox", Type: typ, AggregateID: intent, Version: 1})
}

// FinishBatch looks after the result of a request whether its batch is over, and tells about it. part says that it is in a batch.
func (x Executions) FinishBatch(ctx context.Context, tx pgx.Tx, tenant, intent string) (part bool, e error) {
	var batch string
	var event *string
	e = tx.QueryRow(ctx, "select batch::text,event::text from cufs.finish_batch($1,$2)", tenant, intent).Scan(&batch, &event)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	return true, x.tell(ctx, tx, tenant, batch, "batch.finished", event)
}

// Next is what a plan needs now: "execute" a request, "undo" a step, or nothing.
type Next struct {
	Job, PlanID, IntentID string
	Step                  int
}

// Advance takes a plan as far as it can go without the provider, in the caller's transaction. The id is the plan's, or of
// a request that may be one of its steps.
func (x Executions) Advance(ctx context.Context, tx pgx.Tx, tenant, id string) (n Next, e error) {
	var event *string
	var typ string
	e = tx.QueryRow(ctx, "select coalesce(job,''),plan_id::text,coalesce(step,0),coalesce(intent_id::text,''),event::text,coalesce(event_type,'') from cufs.advance_plan($1,$2)", tenant, id).
		Scan(&n.Job, &n.PlanID, &n.Step, &n.IntentID, &event, &typ)
	if errors.Is(e, pgx.ErrNoRows) {
		return Next{}, nil
	}
	if e != nil {
		return Next{}, e
	}
	return n, x.tell(ctx, tx, tenant, n.PlanID, typ, event)
}

// BeginUndo takes a payout that has to come back for one try, as Begin does.
func (x Executions) BeginUndo(ctx context.Context, tenant, plan string, step int, lease time.Duration) (out Execution, e error) {
	r := provider.Request{ShopID: tenant, Capability: provider.Return}
	var wait int
	e = x.Pool.QueryRow(ctx, "select intent_id::text,amount_minor,currency,recipient_id::text,paid_reference,attempts,wait_seconds from cufs.begin_undo($1,$2,$3,$4)", tenant, plan, step, lease).
		Scan(&r.IntentID, &r.AmountMinor, &r.Currency, &r.RecipientID, &r.Returns, &out.Attempts, &wait)
	if errors.Is(e, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	// A key of its own: with the payout's key a provider would answer about the payout.
	r.IdempotencyKey = r.IntentID + "-return"
	out.Request, out.Wait = r, time.Duration(wait)*time.Second
	return out, e
}

func (x Executions) DelayUndo(ctx context.Context, tenant, plan string, step int, wait time.Duration) error {
	_, e := x.Pool.Exec(ctx, "select cufs.delay_undo($1,$2,$3,$4)", tenant, plan, step, wait)
	return e
}

// FinishUndo writes down a final answer. Advance must follow in the same transaction.
func (x Executions) FinishUndo(ctx context.Context, tx pgx.Tx, tenant, plan string, step int, answer provider.Evidence) error {
	if !answer.Final() {
		return ErrConflict
	}
	_, e := tx.Exec(ctx, "select cufs.finish_undo($1,$2,$3,$4,$5,$6,$7)", tenant, plan, step, string(answer.Outcome), answer.Provider, answer.Reference, answer.Reason)
	return e
}

// BeginSettlement takes a settlement for one try, as Begin does.
func (x Executions) BeginSettlement(ctx context.Context, tenant, id string, lease time.Duration) (out Execution, e error) {
	r := provider.Request{ShopID: tenant, Capability: provider.Settle, IntentID: id, IdempotencyKey: id}
	var stopped *string
	e = Scoped(ctx, x.Pool, tenant, func(tx pgx.Tx) error {
		var wait int
		e := tx.QueryRow(ctx, "select amount_minor,currency,bank_account_id::text,attempts,wait_seconds,stopped::text from cufs.begin_settlement($1,$2,$3)", tenant, id, lease).
			Scan(&r.AmountMinor, &r.Currency, &r.BankAccountID, &out.Attempts, &wait, &stopped)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if e != nil {
			return e
		}
		out.Request, out.Wait = r, time.Duration(wait)*time.Second
		return x.tell(ctx, tx, tenant, id, "settlement.failed", stopped)
	})
	if e == nil && stopped != nil {
		e = ErrNotFound
	}
	return
}

func (x Executions) DelaySettlement(ctx context.Context, tenant, id string, wait time.Duration) error {
	_, e := x.Pool.Exec(ctx, "select cufs.delay_settlement($1,$2,$3)", tenant, id, wait)
	return e
}

// FinishSettlement writes down a final answer, as Finish does.
func (x Executions) FinishSettlement(ctx context.Context, tenant, id string, answer provider.Evidence) error {
	if !answer.Final() {
		return ErrConflict
	}
	typ := "settlement.paid"
	if answer.Outcome == provider.Failed {
		typ = "settlement.failed"
	}
	return Scoped(ctx, x.Pool, tenant, func(tx pgx.Tx) error {
		var event *string
		if e := tx.QueryRow(ctx, "select cufs.finish_settlement($1,$2,$3,$4,$5,$6)::text", tenant, id, string(answer.Outcome), answer.Provider, answer.Reference, answer.Reason).Scan(&event); e != nil {
			return e
		}
		return x.tell(ctx, tx, tenant, id, typ, event)
	})
}

// StalledSettlement is a settlement that no job seems to be working on.
type StalledSettlement struct{ TenantID, SettlementID string }

func (x Executions) StalledSettlements(ctx context.Context, age time.Duration, limit int) ([]StalledSettlement, error) {
	rows, e := x.Pool.Query(ctx, "select tenant::text,settlement::text from cufs.stalled_settlements($1,$2)", age, limit)
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[StalledSettlement])
}

// StalledPlan is a plan that nobody moved for a while.
type StalledPlan struct{ TenantID, PlanID string }

func (x Executions) StalledPlans(ctx context.Context, age time.Duration, limit int) ([]StalledPlan, error) {
	rows, e := x.Pool.Query(ctx, "select tenant::text,plan::text from cufs.stalled_plans($1,$2)", age, limit)
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[StalledPlan])
}
