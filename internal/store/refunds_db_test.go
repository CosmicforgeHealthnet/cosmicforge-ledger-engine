package store_test

import (
	"errors"
	"testing"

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
	x.wantBalance("2500") // approval moves no money
	x.wantCounts(map[string]int{"journal": 1})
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
	list, e := x.f.List(ctx, x.As("owner"), 1, 0)
	if e != nil || len(list) != 1 || list[0].PaymentID != "" {
		t.Fatal(list, e)
	}
	_, e = x.f.Decide(ctx, x.As("checker"), list[0].ID, "approved", "ok")
	if !errors.Is(e, store.ErrPaymentNotRefundable) {
		t.Fatal(e)
	}
	x.decide(list[0].ID, "rejected")
}
