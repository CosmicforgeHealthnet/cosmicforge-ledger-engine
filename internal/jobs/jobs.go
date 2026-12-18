package jobs

import (
	"context"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

type Deliver struct {
	Event events.Event `json:"event"`
}

func (Deliver) Kind() string { return "cufs_event_observe_v1" }

type Worker struct {
	river.WorkerDefaults[Deliver]
	Pool *pgxpool.Pool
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
		_, e := tx.Exec(ctx, `INSERT INTO cufs.event_receipts(tenant_id,mode,event_id,consumer)
    SELECT tenant_id,mode,id,'sandbox_observer_v1' FROM cufs.outbox WHERE tenant_id=$1 AND mode='sandbox' AND id=$2
    ON CONFLICT DO NOTHING`, ev.TenantID, ev.ID)
		return e
	})
}
func Client(pool *pgxpool.Pool, workers int) (*river.Client[pgx.Tx], error) {
	reg := river.NewWorkers()
	river.AddWorker(reg, &Worker{Pool: pool})
	cfg := &river.Config{Workers: reg}
	if workers > 0 {
		cfg.Queues = map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: workers}}
	}
	return river.NewClient(riverpgxv5.New(pool), cfg)
}

type Publisher struct{ Client *river.Client[pgx.Tx] }

func (p Publisher) Publish(ctx context.Context, tx pgx.Tx, ev events.Event) error {
	if e := tx.QueryRow(ctx, `INSERT INTO cufs.outbox(tenant_id,mode,event_type,aggregate_id,version)
 VALUES($1,'sandbox',$2,$3,$4) RETURNING id::text`, ev.TenantID, ev.Type, ev.AggregateID, ev.Version).Scan(&ev.ID); e != nil {
		return e
	}
	_, e := p.Client.InsertTx(ctx, tx, Deliver{Event: ev}, &river.InsertOpts{MaxAttempts: 8})
	return e
}
