package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// asks makes a payout that waits for approval.
func (x fixture) asks(recipient string, amount int64, expires *time.Time) (financial.Intent, error) {
	i := intent("transfer")
	i.AmountMinor, i.RecipientID, i.ExpiresAt = amount, recipient, expires
	out, _, e := x.f.Create(ctx, x.As("maker"), i, testdb.Key())
	return out, e
}

// overdue moves the time of a request into the past. Only the owner of the tables can do this.
func (x fixture) overdue(id string) {
	x.t.Helper()
	if e := x.exec(x.migrator, "alter table cufs.intents disable trigger user; update cufs.intents set created_at=now()-interval '2 days',expires_at=now()-interval '1 minute' where id='"+id+"'; alter table cufs.intents enable trigger user"); e != nil {
		x.t.Fatal(e)
	}
}
func (x fixture) wantClosed(id, state, kind string) financial.Intent {
	x.t.Helper()
	i := x.wantState(id, state)
	if i.Closed != kind {
		x.t.Fatalf("%+v, want %s", i, kind)
	}
	return i
}

func TestCancellingARequest(t *testing.T) {
	x := setup(t)
	pay := x.fund(10_000)
	who, run := x.recipientID(), testdb.Executions(t)
	// Before anybody approved it.
	i, e := x.asks(who, 4000, nil)
	if e != nil {
		t.Fatal(e)
	}
	x.wantMoney("10000", "6000", "4000")
	for _, role := range []string{"auditor", "developer", "sandbox_operator"} {
		_, e = x.f.Cancel(ctx, x.As(role), i.ID, "Wrong person")
		wantErr(t, e, store.ErrForbidden)
	}
	for range 2 {
		if i, e = x.f.Cancel(ctx, x.As("maker"), i.ID, "Wrong person"); e != nil || i.State != "rejected" || i.Closed != "cancelled" || i.ClosedReason != "Wrong person" || i.DecisionReason != "" {
			t.Fatalf("%+v %v", i, e)
		}
	}
	x.wantMoney("10000", "10000", "0")
	_, e = x.f.Cancel(ctx, x.As("owner"), i.ID, "Wrong person")
	wantErr(t, e, store.ErrConflict)
	for _, d := range []string{"approved", "rejected"} {
		_, e = x.f.Decide(ctx, x.As("checker"), i.ID, d, "ok")
		wantErr(t, e, store.ErrConflict)
	}
	// Approved, but not sent. A refund too: its payment can be refunded again.
	refund, e := x.refund(pay, 10_000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	if i, e = x.f.Cancel(ctx, x.As("checker"), refund.ID, "Customer kept it"); e != nil || i.State != "failed" || i.Closed != "cancelled" || i.FailureReason != "Cancelled before it was sent" {
		t.Fatalf("%+v %v", i, e)
	}
	_, e = run.Begin(ctx, x.ID, refund.ID, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	x.wantMoney("10000", "10000", "0")
	if refund, e = x.refund(pay, 10_000); e != nil {
		t.Fatal(e)
	}
	// On its way: too late.
	x.decide(refund.ID, "approved")
	if _, e = run.Begin(ctx, x.ID, refund.ID, time.Minute); e != nil {
		t.Fatal(e)
	}
	_, e = x.f.Cancel(ctx, x.As("owner"), refund.ID, "Late")
	wantErr(t, e, store.ErrConflict)
	if e = run.Finish(ctx, x.ID, refund.ID, answered(provider.Succeeded)); e != nil {
		t.Fatal(e)
	}
	_, e = x.f.Cancel(ctx, x.As("owner"), refund.ID, "Late")
	wantErr(t, e, store.ErrConflict)
	// Payments, other shops, and plain transfers for a shop's server.
	_, e = x.f.Cancel(ctx, x.As("owner"), pay, "x")
	wantErr(t, e, store.ErrForbidden)
	other := testdb.NewTenant(t, x.migrator)
	_, e = x.f.Cancel(ctx, other.As("owner"), refund.ID, "x")
	wantErr(t, e, store.ErrNotFound)
	x.fund(10_000)
	plain, e := x.transfer(5)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.f.Cancel(ctx, x.As(identity.KeyRole), plain, "x")
	wantErr(t, e, store.ErrForbidden)
}

func TestCancellingPartsOfPlansAndBatches(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	who, run := x.recipientID(), testdb.Executions(t)
	p, e := x.plan(financial.PlanStep{Type: "payout", RecipientID: who, AmountMinor: 100})
	if e != nil {
		t.Fatal(e)
	}
	steps, _ := stepsOf(t, x.approve(p.ID))
	_, e = x.f.Cancel(ctx, x.As("owner"), steps[0].IntentID, "x")
	wantErr(t, e, store.ErrConflict)
	// One payout of a batch that waits for its time can be taken out. The others go on.
	b := x.approvedBatch(in(time.Hour), pays(who, 100, 200)...)
	id := itemsOf(t, b)[0].PayoutID
	_, _, e = x.f.Change(ctx, x.As("maker"), id, financial.Change{ChangeReason: "x", AmountMinor: 5}, testdb.Key())
	wantErr(t, e, store.ErrConflict)
	if _, e = x.f.Cancel(ctx, x.As("maker"), id, "Left"); e != nil {
		t.Fatal(e)
	}
	if part, last := x.ended(run, id); !part || last {
		t.Fatal(part, last)
	}
	if b, e = x.f.Batch(ctx, x.As("owner"), b.ID); e != nil || b.State != "approved" || b.Failed != 1 {
		t.Fatalf("%+v %v", b, e)
	}
}

func TestARequestExpires(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	who, run := x.recipientID(), testdb.Executions(t)
	for _, at := range []*time.Time{in(-time.Minute), in(financial.MaxExpiry + time.Hour)} {
		_, e := x.asks(who, 1, at)
		wantErr(t, e, store.ErrExpiry)
	}
	usual, e := x.asks(who, 1000, nil)
	if e != nil {
		t.Fatal(e)
	}
	if at, e := time.Parse(time.RFC3339, usual.ExpiresAt); e != nil || time.Until(at) < 29*24*time.Hour || time.Until(at) > 31*24*time.Hour {
		t.Fatal(usual.ExpiresAt, e)
	}
	waiting, e := x.asks(who, 1000, in(time.Hour))
	if e != nil {
		t.Fatal(e)
	}
	approved, held := x.ready(who, 1000), x.ready(who, 1000)
	if e = run.Expire(ctx, 1000); e != nil {
		t.Fatal(e)
	}
	x.wantState(waiting.ID, "approval_pending")
	for _, id := range []string{waiting.ID, approved, held} {
		x.overdue(id)
	}
	// Over, although nobody closed it yet: it can be turned down, but not approved, changed or sent.
	_, e = x.f.Decide(ctx, x.As("checker"), waiting.ID, "approved", "ok")
	wantErr(t, e, store.ErrExpired)
	_, _, e = x.f.Change(ctx, x.As("maker"), waiting.ID, financial.Change{ChangeReason: "x", AmountMinor: 5}, testdb.Key())
	wantErr(t, e, store.ErrExpired)
	wantCode(t, x.exec(x.api, "update cufs.intents set state='approved' where id=$1", waiting.ID), raised)
	_, e = run.Begin(ctx, x.ID, held, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	x.wantClosed(held, "failed", "expired")
	for range 2 {
		if e = run.Expire(ctx, 1000); e != nil {
			t.Fatal(e)
		}
	}
	x.wantClosed(waiting.ID, "rejected", "expired")
	if i := x.wantClosed(approved, "failed", "expired"); i.FailureReason != "Expired before it was sent" {
		t.Fatalf("%+v", i)
	}
	x.wantClosed(usual.ID, "approval_pending", "")
	x.wantMoney("10000", "9000", "1000")
}

func TestChangingARequest(t *testing.T) {
	x := setup(t)
	pay := x.fund(10_000)
	who, other := x.recipientID(), x.recipientID()
	old, e := x.asks(who, 9000, nil)
	if e != nil {
		t.Fatal(e)
	}
	change := func(id string, c financial.Change) (financial.Intent, error) {
		c.ChangeReason = "Typing mistake"
		out, _, e := x.f.Change(ctx, x.As("maker"), id, c, testdb.Key())
		return out, e
	}
	// What cannot work changes nothing.
	for want, c := range map[error]financial.Change{store.ErrNotEnoughFunds: {AmountMinor: 10_001}, store.ErrRecipientNotFound: {RecipientID: x.ID}, store.ErrInvalid: {}, store.ErrExpiry: {ExpiresAt: in(-time.Hour)}} {
		_, e = change(old.ID, c)
		wantErr(t, e, want)
	}
	_, _, e = x.f.Change(ctx, x.As("checker"), old.ID, financial.Change{ChangeReason: "x", AmountMinor: 5}, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	x.wantClosed(old.ID, "approval_pending", "")
	// The money of the old one is free for the new one.
	c, key := financial.Change{ChangeReason: "Typing mistake", AmountMinor: 9500, RecipientID: other}, testdb.Key()
	first, replay, e := x.f.Change(ctx, x.As("maker"), old.ID, c, key)
	if e != nil || replay || first.State != "approval_pending" || first.AmountMinor != 9500 || first.Recipient.ID != other || first.Replaces != old.ID || first.Reference == old.Reference {
		t.Fatalf("%+v %v", first, e)
	}
	if i := x.wantClosed(old.ID, "rejected", "changed"); i.ReplacedBy != first.ID || i.ClosedReason != "Typing mistake" {
		t.Fatalf("%+v", i)
	}
	x.wantMoney("10000", "500", "9500")
	again, replay, e := x.f.Change(ctx, x.As("maker"), old.ID, c, key)
	if e != nil || !replay || again.ID != first.ID {
		t.Fatal(again, e)
	}
	_, e = change(old.ID, financial.Change{AmountMinor: 1})
	wantErr(t, e, store.ErrConflict)
	// An approval counts for what was approved, never for the changed one.
	x.decide(first.ID, "approved")
	second, e := change(first.ID, financial.Change{AmountMinor: 100})
	if e != nil || second.State != "approval_pending" {
		t.Fatalf("%+v %v", second, e)
	}
	x.wantClosed(first.ID, "failed", "changed")
	x.wantMoney("10000", "9900", "100")
	refund, e := x.refund(pay, 9000)
	if e != nil {
		t.Fatal(e)
	}
	_, e = change(refund.ID, financial.Change{RecipientID: who})
	wantErr(t, e, store.ErrInvalid)
	_, e = change(refund.ID, financial.Change{AmountMinor: 10_001})
	wantErr(t, e, store.ErrRefundExceedsPayment)
	if n, e := change(refund.ID, financial.Change{AmountMinor: 9500}); e != nil || n.PaymentID != pay {
		t.Fatal(n, e)
	}
}

// Cancelling, changing and sending at the same moment: exactly one of them happens.
func TestCancellingWhileARequestIsSent(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	who, run := x.recipientID(), testdb.Executions(t)
	for range 15 {
		id := x.ready(who, 100)
		won := make(chan int, 3)
		count := func(e error, none error) {
			if e == nil {
				won <- 1
				return
			}
			if !errors.Is(e, none) {
				t.Error(e)
			}
			won <- 0
		}
		go func() { _, e := run.Begin(ctx, x.ID, id, time.Minute); count(e, store.ErrNotFound) }()
		go func() { _, e := x.f.Cancel(ctx, x.As("owner"), id, "Stop"); count(e, store.ErrConflict) }()
		go func() {
			_, _, e := x.f.Change(ctx, x.As("maker"), id, financial.Change{ChangeReason: "x", AmountMinor: 90}, testdb.Key())
			count(e, store.ErrConflict)
		}()
		if n := <-won + <-won + <-won; n != 1 {
			t.Fatal(n, "of them happened")
		}
	}
}

func TestTheDatabaseProtectsClosings(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	who, run := x.recipientID(), testdb.Executions(t)
	i, e := x.asks(who, 100, nil)
	if e != nil {
		t.Fatal(e)
	}
	row := "insert into cufs.request_closings(tenant_id,mode,intent_id,kind,actor,reason) values('" + x.ID + "','sandbox',$1,'cancelled','x','y')"
	wantCode(t, x.exec(x.api, row, i.ID), denied)
	wantCode(t, x.exec(x.api, "select * from cufs.expire_requests(1)"), denied)
	wantCode(t, x.exec(x.api, "select cufs.close_intent($1,$2,'expired',null,'y',null)", x.ID, i.ID), denied)
	wantCode(t, x.exec(run.Pool, "select cufs.close_request($1,$2,'x','y',null)", x.ID, i.ID), denied)
	wantCode(t, x.exec(x.migrator, row, i.ID), raised)                                                    // it is still open
	wantCode(t, x.exec(x.migrator, "update cufs.intents set state='rejected' where id=$1", i.ID), raised) // nobody decided or closed it
	wantCode(t, x.exec(x.migrator, "update cufs.intents set expires_at=null where id=$1", i.ID), raised)
	other := testdb.NewTenant(t, x.migrator)
	wantCode(t, x.exec(x.api, "select cufs.close_request($1,$2,'x','y',null)", other.ID, i.ID), raised)
	if _, e = x.f.Cancel(ctx, x.As("maker"), i.ID, "x"); e != nil {
		t.Fatal(e)
	}
	wantCode(t, x.exec(x.migrator, "update cufs.request_closings set reason='z' where intent_id=$1", i.ID), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.request_closings where intent_id=$1", i.ID), raised)
	done := x.ready(who, 100)
	if _, e = run.Begin(ctx, x.ID, done, time.Minute); e != nil {
		t.Fatal(e)
	}
	wantCode(t, x.exec(x.migrator, row, done), raised)
}
