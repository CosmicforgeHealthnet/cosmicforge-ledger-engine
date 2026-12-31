package jobs

import (
	"context"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type Deliver struct {
	Event events.Event `json:"event"`
}

func (Deliver) Kind() string { return "cufs_event_observe_v1" }

type Worker struct {
	river.WorkerDefaults[Deliver]
	Pool  *pgxpool.Pool
	Queue *river.Client[pgx.Tx]
}

func (w *Worker) Work(ctx context.Context, j *river.Job[Deliver]) error {
	ev := j.Args.Event
	if ev.Mode != "sandbox" || !financial.ValidID(ev.TenantID) || !financial.ValidID(ev.ID) {
		return errors.New("invalid event envelope")
	}
	return store.Scoped(ctx, w.Pool, ev.TenantID, func(tx pgx.Tx) error {
		// Check source exists and matches the envelope. No external side effects here.
		var matches bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cufs.outbox WHERE tenant_id=$1 AND mode='sandbox' AND id=$2 AND event_type=$3 AND aggregate_id=$4 AND version=$5)`, ev.TenantID, ev.ID, ev.Type, ev.AggregateID, ev.Version).Scan(&matches); e != nil {
			return e
		}
		if !matches {
			return errors.New("outbox envelope mismatch")
		}
		// The events of one record are handled in their order. One that cannot be handled holds up the others for a minute at most:
		// money that was approved never waits for a message that is broken.
		var early bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cufs.outbox me JOIN cufs.outbox o ON (o.tenant_id,o.mode,o.aggregate_id)=(me.tenant_id,me.mode,me.aggregate_id) AND o.sequence<me.sequence
   WHERE me.tenant_id=$1 AND me.mode='sandbox' AND me.id=$2 AND o.created_at>now()-interval '1 minute'
   AND NOT EXISTS(SELECT 1 FROM cufs.event_receipts r WHERE r.tenant_id=$1 AND r.mode='sandbox' AND r.event_id=o.id))`, ev.TenantID, ev.ID).Scan(&early); e != nil {
			return e
		}
		if early {
			return river.JobSnooze(time.Second)
		}
		_, e := tx.Exec(ctx, `INSERT INTO cufs.event_receipts(tenant_id,mode,event_id,consumer)
    SELECT tenant_id,mode,id,'sandbox_observer_v1' FROM cufs.outbox WHERE tenant_id=$1 AND mode='sandbox' AND id=$2
    ON CONFLICT DO NOTHING`, ev.TenantID, ev.ID)
		if e != nil {
			return e
		}
		// What an app reported is only written down: it tells nobody and moves no money.
		if ev.Type == store.AppEventReceived {
			_, e = tx.Exec(ctx, "select cufs.apply_app_event($1,$2)", ev.TenantID, ev.AggregateID)
			return e
		}
		// The shop's webhooks, notifications and their emails are queued together with the receipt: all or none.
		if e = queueWebhooks(ctx, tx, w.Queue, ev.TenantID, ev.ID); e != nil {
			return e
		}
		// An approval is only permission. Carrying it out is a job of its own, which can take long.
		if ev.Type == "intent."+financial.Approved {
			if _, e = w.Queue.InsertTx(ctx, tx, Execute{TenantID: ev.TenantID, IntentID: ev.AggregateID}, nil); e != nil {
				return e
			}
		}
		if ev.Type == "settlement.processing" {
			_, e = w.Queue.InsertTx(ctx, tx, Settle{TenantID: ev.TenantID, SettlementID: ev.AggregateID}, nil)
			return e
		}
		// The next step of a plan waits for the one before it.
		switch ev.Type {
		case "plan." + financial.Approved, "intent." + financial.Succeeded, "intent." + financial.Failed:
			x := store.Executions{Pool: w.Pool, Queue: Publisher{Client: w.Queue}.Queue}
			if e = advance(ctx, tx, x, w.Queue, ev.TenantID, ev.AggregateID); e != nil {
				return e
			}
		}
		// A batch sends its payouts independently, and tells people about itself, not about each of them.
		if ev.Type == "batch."+financial.Approved {
			if e = sendBatch(ctx, tx, w.Queue, ev.TenantID, ev.AggregateID); e != nil {
				return e
			}
		}
		if ev.Type == "intent."+financial.Succeeded || ev.Type == "intent."+financial.Failed {
			x := store.Executions{Pool: w.Pool, Queue: Publisher{Client: w.Queue}.Queue}
			if part, e := x.FinishBatch(ctx, tx, ev.TenantID, ev.AggregateID); e != nil || part {
				return e
			}
		}
		notify := "select notification::text from cufs.notify_event($1,$2) where send"
		switch about, _, _ := strings.Cut(ev.Type, "."); about {
		case "bank":
			notify = "select notification::text from cufs.notify_bank($1,$2) where send"
		case "settlement":
			notify = "select notification::text from cufs.notify_settlement($1,$2) where send"
		case "dispute":
			notify = "select notification::text from cufs.notify_dispute($1,$2) where send"
		case "plan":
			notify = "select notification::text from cufs.notify_plan($1,$2) where send"
		case "batch":
			notify = "select notification::text from cufs.notify_batch($1,$2) where send"
		case "checkout": // the shop hears of the payment itself; the customer gets a receipt
			if ev.Type != "checkout.paid" {
				return nil
			}
			_, e = w.Queue.InsertTx(ctx, tx, Receipt{TenantID: ev.TenantID, SessionID: ev.AggregateID}, nil)
			return e
		}
		return sendAll(ctx, tx, w.Queue, notify, ev.TenantID, ev.ID)
	})
}

// sendBatch queues every payout of an approved batch, for the moment it was asked for.
func sendBatch(ctx context.Context, tx pgx.Tx, queue *river.Client[pgx.Tx], tenant, batch string) error {
	rows, e := tx.Query(ctx, "select intent::text,coalesce(send_at,now()) from cufs.batch_to_send($1,$2)", tenant, batch)
	if e != nil {
		return e
	}
	jobs, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (river.InsertManyParams, error) {
		var id string
		var at time.Time
		e := row.Scan(&id, &at)
		return river.InsertManyParams{Args: Execute{TenantID: tenant, IntentID: id}, InsertOpts: &river.InsertOpts{ScheduledAt: at}}, e
	})
	if e != nil || len(jobs) == 0 {
		return e
	}
	_, e = queue.InsertManyTx(ctx, tx, jobs)
	return e
}

// sendAll queues an email for every notification that the query made.
func sendAll(ctx context.Context, tx pgx.Tx, queue *river.Client[pgx.Tx], query string, args ...any) error {
	rows, e := tx.Query(ctx, query, args...)
	if e != nil {
		return e
	}
	ids, e := pgx.CollectRows(rows, pgx.RowTo[string])
	if e != nil || len(ids) == 0 {
		return e
	}
	batch := make([]river.InsertManyParams, len(ids))
	for i, id := range ids {
		batch[i] = river.InsertManyParams{Args: Email{NotificationID: id}}
	}
	_, e = queue.InsertManyTx(ctx, tx, batch)
	return e
}

// Inserter queues jobs but never runs them. The API uses it.
func Inserter(pool *pgxpool.Pool) (*river.Client[pgx.Tx], error) {
	return river.NewClient(riverpgxv5.New(pool), &river.Config{})
}

// Options are what the worker needs to tell people about events.
type Options struct {
	Workers int
	Mail    Mailer
	WebURL  string
	Log     *slog.Logger
	Steps   secondstep.Key
	// Webhooks sends deliveries; nil means WebhookClient, the public internet only.
	Webhooks *http.Client
	// Provider carries out refunds and transfers; nil means the test banks, the only ones there are.
	Provider provider.Adapter
	// AlertTo gets an email when something needs a person; empty means the log only.
	AlertTo   string
	BackupAge time.Duration
}

// lostAfter is when a job that a worker held is given to another, because that worker must have died: every job ends sooner by itself,
// or says how long it may take. Until then nobody can queue the same refund or payout again, so this must not be long.
const lostAfter = 2 * time.Minute

// Runner runs jobs: events in one queue; email, webhooks and executions in their own.
func Runner(pool *pgxpool.Pool, o Options) (*river.Client[pgx.Tx], error) {
	queue, e := Inserter(pool)
	if e != nil {
		return nil, e
	}
	reg := river.NewWorkers()
	river.AddWorker(reg, &Worker{Pool: pool, Queue: queue})
	river.AddWorker(reg, &AccountWorker{Pool: pool, Mail: o.Mail, WebURL: o.WebURL, Queue: queue})
	river.AddWorker(reg, &AccountMailWorker{Pool: pool, Mail: o.Mail, WebURL: o.WebURL})
	river.AddWorker(reg, &SignUpWorker{Pool: pool, Mail: o.Mail, WebURL: o.WebURL})
	river.AddWorker(reg, &StepCodeWorker{Pool: pool, Mail: o.Mail, Steps: o.Steps})
	river.AddWorker(reg, &InvitationWorker{Pool: pool, Mail: o.Mail, WebURL: o.WebURL})
	river.AddWorker(reg, &TeamWorker{Pool: pool, Queue: queue})
	river.AddWorker(reg, &EmailWorker{Pool: pool, Mail: o.Mail, WebURL: o.WebURL})
	river.AddWorker(reg, &CleanUpWorker{Pool: pool})
	river.AddWorker(reg, &ReceiptWorker{Pool: pool, Mail: o.Mail})
	if o.Webhooks == nil {
		o.Webhooks = WebhookClient()
	}
	river.AddWorker(reg, &WebhookWorker{Pool: pool, Steps: o.Steps, Client: o.Webhooks})
	if o.Provider == nil {
		o.Provider = provider.Router{Providers: provider.Sandbox, Book: store.Routes{Pool: pool}}
	}
	executions := store.Executions{Pool: pool, Queue: Publisher{Client: queue}.Queue}
	execute := &ExecuteWorker{Executions: executions, Provider: o.Provider, Log: o.Log}
	settle := &SettleWorker{Executions: executions, Provider: o.Provider, Log: o.Log}
	undo := &UndoWorker{Executions: executions, Client: queue, Provider: o.Provider, Log: o.Log}
	river.AddWorker(reg, execute)
	river.AddWorker(reg, settle)
	river.AddWorker(reg, undo)
	river.AddWorker(reg, &MessageWorker{Pool: pool, Execute: execute, Settle: settle, Undo: undo})
	river.AddWorker(reg, &ResumeWorker{Executions: executions})
	river.AddWorker(reg, &AlertWorker{Pool: pool, Mail: o.Mail, To: o.AlertTo, BackupAge: o.BackupAge, Log: o.Log})
	river.AddWorker(reg, &KeyWorker{Pool: pool, Steps: o.Steps, Queue: queue, Log: o.Log})
	return river.NewClient(riverpgxv5.New(pool), &river.Config{
		RescueStuckJobsAfter: lostAfter,
		Workers:              reg, Logger: slog.New(slog.DiscardHandler), ErrorHandler: failures{o.Log},
		Queues: map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: o.Workers}, emailQueue: {MaxWorkers: 2}, webhookQueue: {MaxWorkers: 10}, executionQueue: {MaxWorkers: executionJobs}},
		PeriodicJobs: []*river.PeriodicJob{
			river.NewPeriodicJob(river.PeriodicInterval(24*time.Hour), func() (river.JobArgs, *river.InsertOpts) { return CleanUp{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}),
			river.NewPeriodicJob(river.PeriodicInterval(resumeEvery), func() (river.JobArgs, *river.InsertOpts) { return Resume{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}),
			river.NewPeriodicJob(river.PeriodicInterval(lookEvery), func() (river.JobArgs, *river.InsertOpts) { return Look{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}),
			river.NewPeriodicJob(river.PeriodicInterval(time.Hour), func() (river.JobArgs, *river.InsertOpts) { return MoveKeys{}, nil }, &river.PeriodicJobOpts{RunOnStart: true}),
		},
	})
}

type Publisher struct{ Client *river.Client[pgx.Tx] }

// Announce queues an account event. It carries only the event's ID.
func (p Publisher) Announce(ctx context.Context, tx pgx.Tx, event string) error {
	_, e := p.Client.InsertTx(ctx, tx, AccountEvent{ID: event}, nil)
	return e
}

// AnnounceSignUp queues the answer to a sign-up. It carries only the sign-up's ID.
func (p Publisher) AnnounceSignUp(ctx context.Context, tx pgx.Tx, id string) error {
	_, e := p.Client.InsertTx(ctx, tx, SignUp{ID: id}, nil)
	return e
}

// AnnounceCode queues the email with a challenge's code. It carries only the challenge's ID.
func (p Publisher) AnnounceCode(ctx context.Context, tx pgx.Tx, id string) error {
	_, e := p.Client.InsertTx(ctx, tx, StepCode{ID: id}, nil)
	return e
}

// AnnounceInvitation queues the email of an invitation. It carries only the invitation's ID.
func (p Publisher) AnnounceInvitation(ctx context.Context, tx pgx.Tx, id string) error {
	_, e := p.Client.InsertTx(ctx, tx, Invitation{ID: id}, nil)
	return e
}

// AnnounceMail queues an email about an account to another address. It carries only the email's ID.
func (p Publisher) AnnounceMail(ctx context.Context, tx pgx.Tx, id string) error {
	_, e := p.Client.InsertTx(ctx, tx, AccountMail{ID: id}, nil)
	return e
}

// AnnounceTeam queues a change of a shop's team. It carries only the event's ID.
func (p Publisher) AnnounceTeam(ctx context.Context, tx pgx.Tx, id string) error {
	_, e := p.Client.InsertTx(ctx, tx, TeamEvent{ID: id}, nil)
	return e
}
func (p Publisher) Publish(ctx context.Context, tx pgx.Tx, ev events.Event) error {
	if e := tx.QueryRow(ctx, `INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version)
 VALUES($1,'sandbox',$2,$3,$4) RETURNING id::text`, ev.TenantID, ev.Type, ev.AggregateID, ev.Version).Scan(&ev.ID); e != nil {
		return e
	}
	return p.Queue(ctx, tx, ev)
}

// Queue queues an event that is already in the outbox.
func (p Publisher) Queue(ctx context.Context, tx pgx.Tx, ev events.Event) error {
	_, e := p.Client.InsertTx(ctx, tx, Deliver{Event: ev}, &river.InsertOpts{MaxAttempts: 8})
	return e
}
