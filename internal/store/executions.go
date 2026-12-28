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
func (x Executions) Begin(ctx context.Context, tenant, intent string, lease time.Duration) (out Execution, e error) {
	e = Scoped(ctx, x.Pool, tenant, func(tx pgx.Tx) error {
		var payment, recipient, event *string
		var wait int
		r := provider.Request{IntentID: intent, IdempotencyKey: intent}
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
