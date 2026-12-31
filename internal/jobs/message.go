package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// Message handles what a provider told us about one of our requests. It carries only the message's ID.
type Message struct {
	ID string `json:"id" river:"unique"`
	// Again counts how often a person let a message that was set aside be looked at once more, so that this is a new job.
	Again int `json:"again,omitempty" river:"unique"`
}

func (Message) Kind() string { return "provider_message_v1" }
func (Message) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: executionQueue, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

const lookAgain = 5 * time.Second

// MessageWorker believes nothing in a message: it asks the provider about the request now, and not only when its time comes.
type MessageWorker struct {
	river.WorkerDefaults[Message]
	Pool    *pgxpool.Pool
	Execute *ExecuteWorker
	Settle  *SettleWorker
	Undo    *UndoWorker
}

func (w *MessageWorker) Timeout(*river.Job[Message]) time.Duration { return askFor + 20*time.Second }

func (w *MessageWorker) Work(ctx context.Context, j *river.Job[Message]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid provider message"))
	}
	var job, shop string
	var id *string
	var step *int
	var wait int
	e := w.Pool.QueryRow(ctx, "select job,shop::text,id::text,step,wait from cufs.handle_message($1)", j.Args.ID).Scan(&job, &shop, &id, &step, &wait)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // nothing to ask, or handled before
	}
	if e != nil {
		return e
	}
	if wait > 0 { // somebody has the request for up to a minute, and is mostly done with it much sooner
		return river.JobSnooze(min(time.Duration(wait)*time.Second, lookAgain))
	}
	switch job {
	case "execute":
		e = w.Execute.Work(ctx, &river.Job[Execute]{JobRow: j.JobRow, Args: Execute{TenantID: shop, IntentID: *id}})
	case "settle":
		e = w.Settle.Work(ctx, &river.Job[Settle]{JobRow: j.JobRow, Args: Settle{TenantID: shop, SettlementID: *id}})
	case "undo":
		e = w.Undo.Work(ctx, &river.Job[Undo]{JobRow: j.JobRow, Args: Undo{TenantID: shop, PlanID: *id, Step: *step}})
	}
	// Still no final answer: the request's own job asks again, as it did before the message.
	var later *rivertype.JobSnoozeError
	if errors.As(e, &later) {
		return nil
	}
	return e
}

// QueueMessage queues a provider's message. It carries only the message's ID.
func (p Publisher) QueueMessage(ctx context.Context, tx pgx.Tx, id string) error {
	return p.QueueMessageAgain(ctx, tx, id, 0)
}
func (p Publisher) QueueMessageAgain(ctx context.Context, tx pgx.Tx, id string, again int) error {
	_, e := p.Client.InsertTx(ctx, tx, Message{ID: id, Again: again}, nil)
	return e
}
