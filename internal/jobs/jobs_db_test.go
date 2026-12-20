package jobs_test

import (
	"context"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
)

func TestWorkerRecordsOneReceiptPerGenuineEvent(t *testing.T) {
	ctx := context.Background()
	migrator := testdb.Migrator(t)
	tenant, other := testdb.NewTenant(t, migrator), testdb.NewTenant(t, migrator)
	f := testdb.Financial(t, testdb.API(t))
	intent, _, e := f.Create(ctx, tenant.As("maker"), financial.CreateIntent{Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: testdb.Key()}, testdb.Key())
	if e != nil {
		t.Fatal(e)
	}
	// Creating an intent must enqueue a job that matches its outbox row.
	var ev events.Event
	if e = migrator.QueryRow(ctx, "select args->'event' from river_job where args->'event'->>'aggregate_id'=$1", intent.ID).Scan(&ev); e != nil {
		t.Fatal(e)
	}
	if ev.TenantID != tenant.ID || ev.Type != "intent.created" {
		t.Fatal(ev)
	}
	pool := testdb.Worker(t)
	queue, e := jobs.Inserter(pool)
	if e != nil {
		t.Fatal(e)
	}
	w := &jobs.Worker{Pool: pool, Queue: queue}
	work := func(ev events.Event) error {
		return w.Work(ctx, &river.Job[jobs.Deliver]{Args: jobs.Deliver{Event: ev}})
	}
	for range 2 { // redelivery must be harmless
		if e = work(ev); e != nil {
			t.Fatal(e)
		}
	}
	for name, change := range map[string]func(*events.Event){
		"other tenant": func(x *events.Event) { x.TenantID = other.ID },
		"other type":   func(x *events.Event) { x.Type = "intent.approved" },
		"live mode":    func(x *events.Event) { x.Mode = "live" },
		"bad id":       func(x *events.Event) { x.ID = "nope" },
	} {
		forged := ev
		change(&forged)
		if work(forged) == nil {
			t.Errorf("%s: forged event accepted", name)
		}
	}
	for id, want := range map[string]int{tenant.ID: 1, other.ID: 0} {
		var n int
		e = store.Scoped(ctx, migrator, id, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, "select count(*) from cufs.event_receipts").Scan(&n)
		})
		if e != nil || n != want {
			t.Errorf("receipts = %d, want %d (%v)", n, want, e)
		}
	}
}
