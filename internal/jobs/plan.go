package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

// Undo brings the money of one payout of a plan back. It carries only the IDs.
type Undo struct {
	TenantID string `json:"tenant_id" river:"unique"`
	PlanID   string `json:"plan_id" river:"unique"`
	Step     int    `json:"step" river:"unique"`
}

func (Undo) Kind() string { return "undo_step_v1" }
func (Undo) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: executionQueue, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// advance moves a plan on and queues what comes next, in the same transaction. A request that is no part of a plan is left alone.
func advance(ctx context.Context, tx pgx.Tx, x store.Executions, queue *river.Client[pgx.Tx], tenant, id string) error {
	next, e := x.Advance(ctx, tx, tenant, id)
	if e != nil {
		return e
	}
	switch next.Job {
	case "execute":
		_, e = queue.InsertTx(ctx, tx, Execute{TenantID: tenant, IntentID: next.IntentID}, nil)
	case "undo":
		_, e = queue.InsertTx(ctx, tx, Undo{TenantID: tenant, PlanID: next.PlanID, Step: next.Step}, nil)
	}
	return e
}

// UndoWorker asks the provider for the money back, by the same rules as ExecuteWorker: never twice, and never given up on.
type UndoWorker struct {
	river.WorkerDefaults[Undo]
	Executions store.Executions
	Client     *river.Client[pgx.Tx]
	Provider   provider.Adapter
	Log        *slog.Logger
}

func (w *UndoWorker) Timeout(*river.Job[Undo]) time.Duration { return askFor + 20*time.Second }

func (w *UndoWorker) Work(ctx context.Context, j *river.Job[Undo]) error {
	a := j.Args
	if !financial.ValidID(a.TenantID) || !financial.ValidID(a.PlanID) {
		return river.JobCancel(telemetry.SafeError("invalid undo"))
	}
	x, e := w.Executions.BeginUndo(ctx, a.TenantID, a.PlanID, a.Step, executionLease)
	return try(ctx, w.Provider, w.Log, x, e,
		func(answer provider.Evidence) error {
			return store.Scoped(ctx, w.Executions.Pool, a.TenantID, func(tx pgx.Tx) error {
				if e := w.Executions.FinishUndo(ctx, tx, a.TenantID, a.PlanID, a.Step, answer); e != nil {
					return e
				}
				return advance(ctx, tx, w.Executions, w.Client, a.TenantID, a.PlanID)
			})
		},
		func(wait time.Duration) error {
			return w.Executions.DelayUndo(ctx, a.TenantID, a.PlanID, a.Step, wait)
		},
		"no final answer about a return from the provider", "plan", a.PlanID, "step", a.Step)
}
