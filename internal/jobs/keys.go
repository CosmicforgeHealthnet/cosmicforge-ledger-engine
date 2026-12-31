package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// MoveKeys brings everything to the main key that this worker uses. Except after a change there is nothing to do.
type MoveKeys struct{}

func (MoveKeys) Kind() string { return "move_keys_v1" }

const tellAtOnce = 200

type KeyWorker struct {
	river.WorkerDefaults[MoveKeys]
	Pool  *pgxpool.Pool
	Steps secondstep.Key
	Queue *river.Client[pgx.Tx]
	Log   *slog.Logger
}

func (w *KeyWorker) Timeout(*river.Job[MoveKeys]) time.Duration { return 10 * time.Minute }

func (w *KeyWorker) Work(ctx context.Context, _ *river.Job[MoveKeys]) error {
	key, e := store.KeyInUse(ctx, w.Pool, w.Steps)
	if e != nil {
		return e
	}
	moved, stuck, e := store.MoveToKey(ctx, w.Pool, key)
	if moved+stuck > 0 {
		w.Log.Info("moved to the main key", "key", key.ID(), "moved", moved, "unreadable", stuck)
	}
	if e != nil {
		return e
	}
	// Backup codes cannot be moved. Their owners hear once that they need new ones.
	for told := tellAtOnce; told == tellAtOnce; {
		if e = pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
			rows, e := tx.Query(ctx, "select cufs.backup_codes_to_tell($1,$2)::text", key.ID(), tellAtOnce)
			if e != nil {
				return e
			}
			ids, e := pgx.CollectRows(rows, pgx.RowTo[string])
			told = len(ids)
			for _, id := range ids {
				if e == nil {
					_, e = w.Queue.InsertTx(ctx, tx, AccountEvent{ID: id}, nil)
				}
			}
			return e
		}); e != nil {
			return e
		}
	}
	return nil
}
