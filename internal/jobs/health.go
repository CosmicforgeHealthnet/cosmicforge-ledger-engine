package jobs

import (
	"context"

	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CheckQueue confirms that River's job table is reachable.
func CheckQueue(ctx context.Context, p *pgxpool.Pool) error {
	var any bool
	return p.QueryRow(ctx, "select exists(select 1 from river_job)").Scan(&any)
}

// CheckWorker confirms that a worker is running. Running workers keep one leader elected and
// renew it every few seconds; the API's client never starts, so it can never be the leader.
// After a crash the old election takes a few seconds to expire.
func CheckWorker(ctx context.Context, p *pgxpool.Pool) error {
	var alive bool
	if e := p.QueryRow(ctx, "select exists(select 1 from river_leader where expires_at>now())").Scan(&alive); e != nil {
		return e
	}
	if !alive {
		return telemetry.SafeError("no running worker")
	}
	return nil
}
