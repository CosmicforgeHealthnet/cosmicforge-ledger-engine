package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestPartialRefundsAreCappedAtThePayment(t *testing.T) {
	x := setup(t)
	pay := x.confirmed()
	first, e := x.refund(pay.ID, 1000)
	if e != nil || first.PaymentID != pay.ID || first.State != "approval_pending" {
		t.Fatal(first, e)
	}
	_, e = x.refund(pay.ID, 1501) // a pending refund already counts
	wantErr(t, e, store.ErrRefundExceedsPayment)
	x.decide(first.ID, "approved")
	_, e = x.refund(pay.ID, 1501) // and so does an approved one
	wantErr(t, e, store.ErrRefundExceedsPayment)
	second, e := x.refund(pay.ID, 1500) // exactly the remainder
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.refund(pay.ID, 1)
	wantErr(t, e, store.ErrRefundExceedsPayment)
	x.decide(second.ID, "rejected") // releases 1500
	if _, e = x.refund(pay.ID, 1500); e != nil {
		t.Fatal(e)
	}
	x.wantBalance("2462") // the payment less its fee: approval moves no money
	x.wantCounts(map[string]int{"journal": 2})
}
func TestRefundNeedsAConfirmedPaymentOfTheSameMerchant(t *testing.T) {
	x := setup(t)
	_, e := x.refund(x.create("payment").ID, 1)
	wantErr(t, e, store.ErrPaymentNotRefundable)
	_, e = x.refund(x.create("transfer").ID, 1)
	wantErr(t, e, store.ErrPaymentNotRefundable)
	_, e = x.refund(x.create("refund").ID, 1)
	wantErr(t, e, store.ErrPaymentNotRefundable)
	_, e = x.refund("00000000-0000-4000-8000-000000000000", 1)
	wantErr(t, e, store.ErrPaymentNotFound)
	other := x
	other.Tenant = testdb.NewTenant(t, x.migrator)
	_, e = x.refund(other.confirmed().ID, 1)
	wantErr(t, e, store.ErrPaymentNotFound)
}
func TestConcurrentRefundsCannotOvershoot(t *testing.T) {
	x := setup(t)
	pay := x.confirmed()
	errs := race(func(int) error { _, e := x.refund(pay.ID, 1000); return e })
	won := 0
	for _, e := range errs {
		if e == nil {
			won++
		} else {
			wantErr(t, e, store.ErrRefundExceedsPayment)
		}
	}
	if won != 2 { // 2 x 1000 fits in 2500, 3 x 1000 does not
		t.Fatalf("%d refunds accepted: %v", won, errs)
	}
}

// A retry must return the original refund even though nothing is left to refund.
func TestRefundReplayAfterPaymentIsExhausted(t *testing.T) {
	x := setup(t)
	in, key := intent("refund"), testdb.Key()
	in.PaymentID = x.confirmed().ID
	first, _, e := x.f.Create(ctx, x.As("maker"), in, key)
	if e != nil {
		t.Fatal(e)
	}
	again, replay, e := x.f.Create(ctx, x.As("maker"), in, key)
	if e != nil || !replay || again != first {
		t.Fatal(again, replay, e)
	}
}

const rawIntent = "insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,payment_id) values($1,'sandbox',$2,$3,'NGN',$4,'approval_pending','someone',$5)"

// The database must hold the cap by itself, including against concurrent writers.
func TestDatabaseEnforcesRefundRules(t *testing.T) {
	x := setup(t)
	pay, unconfirmed := x.confirmed(), x.create("payment")
	raw := func(kind string, amount int, payment any) error {
		return x.exec(x.api, rawIntent, x.ID, kind, amount, testdb.Key(), payment)
	}
	wantCode(t, raw("refund", 2501, pay.ID), raised)
	wantCode(t, raw("refund", 1, unconfirmed.ID), raised)
	wantCode(t, raw("transfer", 1, pay.ID), "23514") // check_violation
	won := 0
	for _, e := range race(func(int) error { return raw("refund", 1000, pay.ID) }) {
		if e == nil {
			won++
		} else {
			wantCode(t, e, raised)
		}
	}
	if won != 2 {
		t.Fatalf("%d refunds accepted", won)
	}
	wantCode(t, x.exec(x.migrator, "update cufs.intents set payment_id=null where kind='refund'"), raised)
}

// Refunds written by the previous release have no payment and may only be rejected.
func TestUnlinkedRefundCanOnlyBeRejected(t *testing.T) {
	x := setup(t)
	if e := x.exec(x.api, rawIntent, x.ID, "refund", 100, testdb.Key(), nil); e != nil {
		t.Fatal(e)
	}
	list, _, e := x.f.List(ctx, x.As("owner"), store.IntentFilter{Limit: 1})
	if e != nil || len(list) != 1 || list[0].PaymentID != "" {
		t.Fatal(list, e)
	}
	_, e = x.f.Decide(ctx, x.As("checker"), list[0].ID, "approved", "ok")
	if !errors.Is(e, store.ErrPaymentNotRefundable) {
		t.Fatal(e)
	}
	x.decide(list[0].ID, "rejected")
}

// whileRefundIsUncommitted holds an uncommitted refund of 2000 open, starts attempt, commits once
// attempt is waiting for it (or has finished without waiting), and returns attempt's result.
// Unlike a plain race, this fails every time if the payment row is not locked.
func (x fixture) whileRefundIsUncommitted(payment string, attempt func() error) error {
	x.t.Helper()
	tx, e := x.api.Begin(ctx)
	if e != nil {
		x.t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if e = store.Scope(ctx, tx, x.ID); e != nil {
		x.t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, rawIntent, x.ID, "refund", 2000, testdb.Key(), payment); e != nil {
		x.t.Fatal(e)
	}
	var pid int
	if e = tx.QueryRow(ctx, "select pg_backend_pid()").Scan(&pid); e != nil {
		x.t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { done <- attempt() }()
	for waiting := false; !waiting; {
		select {
		case early := <-done:
			if e = tx.Commit(ctx); e != nil {
				x.t.Fatal(e)
			}
			return early
		case <-time.After(10 * time.Millisecond):
			if e = x.migrator.QueryRow(ctx, "select exists(select 1 from pg_stat_activity where $1=any(pg_blocking_pids(pid)))", pid).Scan(&waiting); e != nil {
				x.t.Fatal(e)
			}
		}
	}
	if e = tx.Commit(ctx); e != nil {
		x.t.Fatal(e)
	}
	return <-done
}
func TestRefundWaitsForAnUncommittedRefund(t *testing.T) {
	x := setup(t)
	pay := x.confirmed()
	e := x.whileRefundIsUncommitted(pay.ID, func() error { _, e := x.refund(pay.ID, 1000); return e })
	wantErr(t, e, store.ErrRefundExceedsPayment)
	pay = x.confirmed()
	e = x.whileRefundIsUncommitted(pay.ID, func() error {
		return x.exec(x.api, rawIntent, x.ID, "refund", 1000, testdb.Key(), pay.ID)
	})
	wantCode(t, e, raised)
}
