package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// rule sets the risk rule of this shop. Zero means none.
func (x fixture) rule(kind string, stop, review, count, wait int64) {
	x.t.Helper()
	r := financial.RiskRule{Kind: kind}
	for v, to := range map[*int64]**int64{&stop: &r.StopOver, &review: &r.ReviewOver, &count: &r.ReviewCount, &wait: &r.WaitHours} {
		if *v > 0 {
			*to = v
		}
	}
	if e := (store.Merchants{Pool: x.migrator}).SetRiskRule(ctx, x.ID, r, "Test"); e != nil {
		x.t.Fatal(e)
	}
}

// ready is an approved payout to a recipient.
func (x fixture) ready(recipient string, amount int64) string {
	x.t.Helper()
	in := intent("transfer")
	in.AmountMinor, in.RecipientID = amount, recipient
	i, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	if e != nil {
		x.t.Fatal(e)
	}
	x.decide(i.ID, "approved")
	return i.ID
}

// looks lets the worker look at a request, and says whether it took it, holds it or has nothing to do.
func (x fixture) looks(id string) string {
	x.t.Helper()
	out, e := testdb.Executions(x.t).Begin(ctx, x.ID, id, time.Minute)
	switch {
	case e == nil && out.Wait > 0 && out.Wait <= 15*time.Minute && out.Attempts == 0:
		return "held"
	case e == nil && out.Attempts > 0:
		return "sent"
	case e == store.ErrNotFound:
		return "nothing"
	}
	x.t.Fatal(out, e)
	return ""
}
func (x fixture) want(id, looks, state, hold string) financial.Intent {
	x.t.Helper()
	if got := x.looks(id); got != looks {
		x.t.Fatalf("%s, want %s", got, looks)
	}
	i := x.wantState(id, state)
	if i.Hold != hold || (i.HoldUntil != "") != (hold == "waiting") {
		x.t.Fatalf("hold %q until %q, want %q", i.Hold, i.HoldUntil, hold)
	}
	return i
}

// cases are the waiting requests of this shop.
func (x fixture) cases() (out []store.RiskCase) {
	x.t.Helper()
	all, e := store.Merchants{Pool: x.migrator}.RiskCases(ctx)
	if e != nil {
		x.t.Fatal(e)
	}
	for _, c := range all {
		if c.MerchantID == x.ID {
			out = append(out, c)
		}
	}
	return
}

func TestAPersonLooksAtALargeAmount(t *testing.T) {
	x := setup(t)
	x.fund(100_000)
	m, to := store.Merchants{Pool: x.migrator}, x.recipientID()
	x.rule("transfer", 5000, 1000, 0, 0)
	x.want(x.ready(to, 1000), "sent", "processing", "")
	let, stop, over := x.ready(to, 1001), x.ready(to, 5000), x.ready(to, 5001)
	for range 2 {
		x.want(let, "held", "approved", "in_review")
	}
	x.want(stop, "held", "approved", "in_review")
	if got := x.want(over, "nothing", "failed", ""); got.FailureReason != "Stopped by a risk check" {
		t.Fatal(got.FailureReason)
	}
	x.wantMoney("100000", "92999", "7001") // what was stopped is free again, the rest is held
	c := x.cases()
	if len(c) != 2 || c[0].RequestID != let || c[0].AmountMinor != 1001 || c[0].Why != "Large amount" || c[0].Recipient == "" {
		t.Fatalf("%+v", c)
	}
	// Other rules do not end a case. Only a decision with a name and a reason does, once.
	x.rule("transfer", 0, 0, 0, 0)
	x.want(let, "held", "approved", "in_review")
	if m.DecideRisk(ctx, x.ID, let, "allow", "", "ok") == nil || m.DecideRisk(ctx, x.ID, let, "allow", "Ada", " ") == nil || m.DecideRisk(ctx, x.ID, let, "maybe", "Ada", "ok") == nil {
		t.Fatal("a decision without what it needs")
	}
	wantErr(t, m.DecideRisk(ctx, setup(t).ID, let, "allow", "Ada", "ok"), store.ErrNoCase)
	wantErr(t, m.DecideRisk(ctx, x.ID, let, "allow", "Ada", "Called the shop"), nil)
	wantErr(t, m.DecideRisk(ctx, x.ID, let, "stop", "Ada", "Changed my mind"), store.ErrNoCase)
	wantErr(t, m.DecideRisk(ctx, x.ID, stop, "stop", "Ada", "The shop did not know it"), nil)
	x.want(let, "sent", "processing", "")
	x.want(stop, "nothing", "failed", "")
	x.want(stop, "nothing", "failed", "")
	if len(x.cases()) != 0 {
		t.Fatal(x.cases())
	}
	var events int
	if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "select count(*) from cufs.outbox where aggregate_id=any($1) and event_type='intent.failed'", []string{stop, over}).Scan(&events)
	}); e != nil || events != 2 {
		t.Fatal(events, e)
	}
	// The database keeps to it, whatever the program does.
	wantCode(t, x.exec(x.migrator, "update cufs.risk_checks set state='allowed' where intent_id=$1", stop), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.risk_checks"), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.risk_rules set stop_over_minor=null where tenant_id=$1", x.ID), raised)
	wantCode(t, x.exec(x.api, "insert into cufs.risk_rules(tenant_id,kind,reason) values($1,'transfer','x')", x.ID), denied)
	wantCode(t, x.exec(x.api, "update cufs.risk_checks set state='allowed'"), denied)
	wantCode(t, x.exec(x.api, "select cufs.check_risk($1,$2)", x.ID, let), denied)
	wantCode(t, x.exec(testdb.Worker(t), "select 1 from cufs.risk_checks"), denied)
	third := x.ready(to, 100)
	x.rule("transfer", 0, 1, 0, 0)
	x.want(third, "held", "approved", "in_review")
	wantCode(t, x.exec(x.migrator, "update cufs.risk_checks set state='allowed' where intent_id=$1", third), raised)
	// A request that may not leave any more is no case.
	if _, e := x.f.DisableRecipient(ctx, x.As("maker"), to); e != nil {
		t.Fatal(e)
	}
	x.want(third, "nothing", "failed", "")
	wantErr(t, m.DecideRisk(ctx, x.ID, third, "allow", "Ada", "ok"), store.ErrNoCase)
	if len(x.cases()) != 0 {
		t.Fatal(x.cases())
	}
}

func TestManyRequestsInOneDay(t *testing.T) {
	x := setup(t)
	pay := x.fund(100_000)
	x.rule("transfer", 0, 0, 2, 0)
	to := x.recipientID()
	first, second, third := x.ready(to, 10), x.ready(to, 10), x.ready(to, 10)
	x.want(third, "held", "approved", "in_review")
	x.want(first, "sent", "processing", "")
	x.want(second, "sent", "processing", "")
	refund, e := x.refund(pay, 10) // each kind has its own rule
	if e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	x.want(refund.ID, "sent", "processing", "")
	x.rule("refund", 0, 5, 0, 0)
	if refund, e = x.refund(pay, 10); e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	x.want(refund.ID, "held", "approved", "in_review")
}

func TestANewRecipientWaits(t *testing.T) {
	x := setup(t)
	x.fund(100_000)
	x.rule("transfer", 0, 5000, 0, 24)
	var known string
	if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `insert into cufs.recipients(tenant_id,mode,bank_code,bank,holder,last4,created_by,created_at) values($1,'sandbox','000000','Example Bank','ADA TEST','1234','maker',now()-interval '25 hours') returning id::text`, x.ID).Scan(&known)
	}); e != nil {
		t.Fatal(e)
	}
	x.want(x.ready(known, 100), "sent", "processing", "")
	fresh := x.recipientID()
	waits, large := x.ready(fresh, 100), x.ready(fresh, 5001)
	i := x.want(waits, "held", "approved", "waiting")
	until, e := time.Parse(time.RFC3339, i.HoldUntil)
	if left := time.Until(until); e != nil || left < 23*time.Hour || left > 24*time.Hour {
		t.Fatal(i.HoldUntil, e)
	}
	x.want(large, "held", "approved", "in_review")
	if len(x.cases()) != 1 { // nobody has to decide what only waits
		t.Fatal(x.cases())
	}
	wantErr(t, store.Merchants{Pool: x.migrator}.DecideRisk(ctx, x.ID, waits, "allow", "Ada", "ok"), store.ErrNoCase)
	// It is looked at again with the rules of that moment.
	x.rule("transfer", 0, 0, 0, 0)
	x.want(waits, "sent", "processing", "")

	// What is held is not lost, and is not stalled while its job looks at it.
	stalled := func() bool {
		all, e := testdb.Executions(t).Stalled(ctx, -time.Hour, 100_000)
		if e != nil {
			t.Fatal(e)
		}
		for _, s := range all {
			if s.IntentID == large {
				return true
			}
		}
		return false
	}
	if stalled() {
		t.Fatal("a job looks at it")
	}
	if e = store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, "update cufs.risk_checks set checked_at=now()-interval '2 hours' where intent_id=$1", large)
		return e
	}); e != nil || !stalled() {
		t.Fatal("nobody looks at it any more", e)
	}
}

func TestAStoppedPaymentIsNeverMade(t *testing.T) {
	x := setup(t)
	card := x.savedCard()
	x.rule("payment", 4000, 0, 0, 0)
	in := intent("payment")
	in.AmountMinor = 4001
	_, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	wantErr(t, e, store.ErrStoppedByRisk)
	_, _, e = x.f.CreateCheckout(ctx, x.As("maker"), checkout.New{AmountMinor: 4001, ReturnURL: "https://shop.example/done"}, testdb.Key(), testdb.Steps().CheckoutToken)
	wantErr(t, e, store.ErrStoppedByRisk)
	_, _, e = x.f.ChargeSavedCard(ctx, x.As("maker"), card.ID, store.Charge{AmountMinor: 4001, Currency: "NGN"}, testdb.Key())
	wantErr(t, e, store.ErrStoppedByRisk)
	wantCode(t, x.exec(x.api, "insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by) values($1,'sandbox','payment',4001,'NGN',$2,'created','x')", x.ID, testdb.Key()), raised)
	in.AmountMinor = 4000
	if _, _, e = x.f.Create(ctx, x.As("maker"), in, testdb.Key()); e != nil {
		t.Fatal(e)
	}
}

func TestSettlementsWaitAfterTheAccountChanged(t *testing.T) {
	x := setup(t)
	x.fund(5000)
	x.rule("settlement", 0, 0, 0, 48)
	pay := func() error {
		list, _ := x.settlements(store.SettlementFilter{})
		if len(list) == 0 {
			t.Fatal("nothing is due")
		}
		_, e := x.f.PaySettlement(ctx, x.As("sandbox_operator"), list[0].Amount)
		return e
	}
	x.bank("4821")
	wantErr(t, pay(), nil) // the first account is no change
	x.fund(6000)
	other := x.bank("1111")
	q, e := x.f.RequestDefault(ctx, x.As("maker"), other)
	if e == nil {
		_, e = x.f.DecideBank(ctx, x.As("checker"), q.ID, "approved", "ok")
	}
	if e != nil {
		t.Fatal(e)
	}
	wantErr(t, pay(), store.ErrBankAccountNew)
	x.rule("settlement", 0, 0, 0, 0)
	wantErr(t, pay(), nil)
}

func TestARiskRuleForEveryShop(t *testing.T) {
	x := setup(t)
	x.rule("transfer", 70, 0, 0, 0)
	other := setup(t)
	// Rolled back, so that no other test notices.
	e := store.Scoped(ctx, x.migrator, other.ID, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "insert into cufs.risk_rules(kind,stop_over_minor,reason) values('transfer',50,'Test')"); e != nil {
			return e
		}
		for shop, want := range map[string]int64{other.ID: 50, x.ID: 70} {
			var got int64
			if e := store.Scope(ctx, tx, shop); e != nil {
				return e
			}
			if e := tx.QueryRow(ctx, "select stop_over_minor from cufs.risk_rule($1,'transfer')", shop).Scan(&got); e != nil {
				return e
			}
			if got != want {
				t.Error(got, want)
			}
		}
		return store.ErrConflict
	})
	wantErr(t, e, store.ErrConflict)
	if e = (store.Merchants{Pool: x.migrator}).SetRiskRule(ctx, x.ID, financial.RiskRule{Kind: "transfer"}, ""); e == nil {
		t.Fatal("no reason")
	}
}
