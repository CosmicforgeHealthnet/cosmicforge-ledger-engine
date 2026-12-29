package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// executionQueue keeps a slow provider away from everything else.
const executionQueue = "executions"

const (
	// askFor is how long a provider may take to answer. The lease is longer, so a try is over before the next begins.
	askFor         = 20 * time.Second
	executionLease = time.Minute
	// A request is picked up again when nothing happened to it for this long.
	stalledAfter  = 2 * time.Minute
	resumeEvery   = 5 * time.Minute
	resumeAtOnce  = 500
	worthALook    = 6 // tries without an answer, about an hour, before the log warns
	executionJobs = 5
)

// asks is the wait after each try without a final answer. The last one repeats: money is never given up on.
var asks = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour}

// Execute carries out one approved refund or transfer. It carries only the IDs.
type Execute struct {
	TenantID string `json:"tenant_id" river:"unique"`
	IntentID string `json:"intent_id" river:"unique"`
}

func (Execute) Kind() string { return "execute_v1" }
func (Execute) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: executionQueue, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// ExecuteWorker asks the provider and writes down what it says. It decides nothing about money itself.
type ExecuteWorker struct {
	river.WorkerDefaults[Execute]
	Executions store.Executions
	Provider   provider.Adapter
	Log        *slog.Logger
}

func (w *ExecuteWorker) Timeout(*river.Job[Execute]) time.Duration { return askFor + 20*time.Second }

func (w *ExecuteWorker) Work(ctx context.Context, j *river.Job[Execute]) error {
	a := j.Args
	if !financial.ValidID(a.TenantID) || !financial.ValidID(a.IntentID) {
		return river.JobCancel(telemetry.SafeError("invalid execution"))
	}
	x, e := w.Executions.Begin(ctx, a.TenantID, a.IntentID, executionLease)
	if errors.Is(e, store.ErrNotFound) {
		return nil // finished already
	}
	if e != nil {
		return e
	}
	if x.Wait > 0 {
		return river.JobSnooze(x.Wait)
	}
	if answer := ask(ctx, w.Provider, x); answer.Final() {
		return w.Executions.Finish(ctx, a.TenantID, a.IntentID, answer)
	}
	wait := asks[min(x.Attempts, len(asks))-1]
	if e = w.Executions.Delay(ctx, a.TenantID, a.IntentID, wait); e != nil {
		return e
	}
	if x.Attempts >= worthALook && w.Log != nil {
		w.Log.Warn("no final answer from the provider", "intent", a.IntentID, "attempts", x.Attempts)
	}
	return river.JobSnooze(wait)
}

// ask sends the request the first time. Later it only asks what became of it, and sends it again only when the
// provider never received it: the worker may have stopped between writing "processing" and sending.
func ask(ctx context.Context, bank provider.Adapter, x store.Execution) provider.Evidence {
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	if x.Attempts > 1 {
		answer, e := bank.Verify(ctx, x.Request)
		if e != nil {
			return provider.Evidence{Outcome: provider.Unknown}
		}
		if answer.Outcome != provider.NotFound {
			return complete(answer)
		}
	}
	answer, e := bank.Execute(ctx, x.Request)
	if e != nil {
		return provider.Evidence{Outcome: provider.Unknown}
	}
	return complete(answer)
}

// complete makes a refusal fit to be stored, whatever the provider wrote as its reason.
func complete(e provider.Evidence) provider.Evidence {
	if e.Outcome == provider.Failed {
		if r := []rune(e.Reason); len(r) == 0 {
			e.Reason = "The provider gave no reason"
		} else if len(r) > 200 {
			e.Reason = string(r[:200])
		}
	}
	return e
}

// Resume looks for approved requests and open plans that no job works on, and queues them again.
type Resume struct{}

func (Resume) Kind() string                 { return "resume_executions_v1" }
func (Resume) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 3} }

type ResumeWorker struct {
	river.WorkerDefaults[Resume]
	Executions store.Executions
}

func (w *ResumeWorker) Work(ctx context.Context, _ *river.Job[Resume]) error {
	stalled, e := w.Executions.Stalled(ctx, stalledAfter, resumeAtOnce)
	if e != nil {
		return e
	}
	queue := river.ClientFromContext[pgx.Tx](ctx)
	if len(stalled) == 0 {
		return w.plans(ctx, queue)
	}
	batch := make([]river.InsertManyParams, len(stalled))
	for i, s := range stalled {
		batch[i] = river.InsertManyParams{Args: Execute{TenantID: s.TenantID, IntentID: s.IntentID}}
	}
	if _, e = queue.InsertMany(ctx, batch); e != nil {
		return e
	}
	return w.plans(ctx, queue)
}

// plans moves every plan on that stood still. One that cannot move does not hold up the others.
func (w *ResumeWorker) plans(ctx context.Context, queue *river.Client[pgx.Tx]) error {
	stalled, e := w.Executions.StalledPlans(ctx, stalledAfter, resumeAtOnce)
	if e != nil {
		return e
	}
	var problems []error
	for _, s := range stalled {
		problems = append(problems, store.Scoped(ctx, w.Executions.Pool, s.TenantID, func(tx pgx.Tx) error {
			return advance(ctx, tx, w.Executions, queue, s.TenantID, s.PlanID)
		}))
	}
	return errors.Join(problems...)
}
