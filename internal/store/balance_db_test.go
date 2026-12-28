package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestPaymentsCanBeUsedOnTheNextWorkingDay(t *testing.T) {
	for day, want := range map[string]string{
		"2026-12-14": "2026-12-15", // Monday
		"2026-12-17": "2026-12-18", // Thursday
		"2026-12-18": "2026-12-21", // Friday
		"2026-12-19": "2026-12-21", // Saturday
		"2026-12-20": "2026-12-21", // Sunday
		"2026-12-31": "2027-01-01",
	} {
		from, _ := time.Parse(time.DateOnly, day)
		if got := store.AvailableOn(from).Format(time.DateOnly); got != want {
			t.Errorf("%s: got %s, want %s", day, got, want)
		}
	}
}

func TestBalanceAddsUp(t *testing.T) {
	x := setup(t)
	owner := x.As("owner")
	check := func(at time.Time, total, available, pending, held string) store.Balance {
		t.Helper()
		b, e := x.f.BalanceAt(ctx, owner, at)
		if e != nil || b.PayableMinor != total || b.Available != available || b.Pending != pending || b.Held != held {
			t.Fatalf("%+v %v", b, e)
		}
		return b
	}
	now := time.Now()
	if b := check(now, "0", "0", "0", "0"); b.NextDay != "" || b.NextAmount != "0" {
		t.Fatalf("%+v", b)
	}
	pay := x.confirmed()
	x.create("payment") // not paid, so it counts nowhere
	lagos := time.FixedZone("Lagos", 3600)
	if b := check(now, "2462", "0", "2462", "0"); b.NextAmount != "2462" || b.NextDay != store.AvailableOn(time.Now().In(lagos)).Format(time.DateOnly) {
		t.Fatalf("%+v", b)
	}
	later := now.AddDate(0, 0, 10)
	check(later, "2462", "2462", "0", "0")

	refund, e := x.refund(pay.ID, 1000)
	if e != nil {
		t.Fatal(e)
	}
	check(later, "2462", "1462", "0", "1000")
	// Approved is only permission: the money stays held until the refund is carried out.
	if _, e = x.f.Decide(ctx, x.As("checker"), refund.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	transfer := x.create("transfer")
	if b := check(later, "7462", "3962", "0", "3500"); b.PendingTransfers != 1 {
		t.Fatalf("%+v", b)
	}
	if _, e = x.f.Decide(ctx, x.As("checker"), transfer.ID, "rejected", "no"); e != nil {
		t.Fatal(e)
	}
	if b := check(later, "7462", "6462", "0", "1000"); b.PendingTransfers != 0 {
		t.Fatalf("%+v", b)
	}
	testdb.Execute(t, x.ID, refund.ID)
	check(later, "6462", "6462", "0", "0")
}
