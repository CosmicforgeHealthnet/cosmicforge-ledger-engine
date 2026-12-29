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
	"github.com/jackc/pgx/v5"
)

// limited sets limits, which another person approves. Zero means none.
func (x fixture) limited(who, kind string, payment, day, month int64) {
	x.t.Helper()
	in := financial.NewLimit{Reason: "Test"}
	in.AppliesTo, in.Kind = who, kind
	for v, to := range map[*int64]**int64{&payment: &in.PerPayment, &day: &in.PerDay, &month: &in.PerMonth} {
		if *v > 0 {
			*to = v
		}
	}
	q, _, e := x.f.RequestLimit(ctx, x.As("maker"), in, testdb.Key())
	if e == nil {
		q, e = x.f.DecideLimit(ctx, x.As("checker"), q.ID, "approved", "ok")
	}
	if e != nil || q.State != "approved" {
		x.t.Fatalf("%+v %v", q, e)
	}
}
func (x fixture) send(p identity.Principal, amount int64) (string, error) {
	in := intent("transfer")
	in.AmountMinor = amount
	out, _, e := x.f.Create(ctx, p, in, testdb.Key())
	return out.ID, e
}

func TestLimitsOfAShop(t *testing.T) {
	x := setup(t)
	pay := x.fund(1_000_000)
	x.limited("shop", "transfer", 5000, 8000, 10_000)
	_, e := x.transfer(5001)
	wantErr(t, e, store.ErrOverPaymentLimit)
	first, e := x.transfer(5000)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.send(x.As("owner"), 3001) // the shop's limit is for everybody together
	wantErr(t, e, store.ErrOverDailyLimit)
	if _, e = x.send(x.As("owner"), 3000); e != nil {
		t.Fatal(e)
	}
	_, e = x.transfer(1)
	wantErr(t, e, store.ErrOverDailyLimit)
	if _, e = x.refund(pay, 100_000); e != nil {
		t.Fatal("refunds have limits of their own:", e)
	}
	// What was turned down does not count any more.
	x.decide(first, "rejected")
	if _, e = x.transfer(5000); e != nil {
		t.Fatal(e)
	}
	// Without a limit for a day, the month still counts. The last approved limits replace the ones before.
	x.limited("shop", "transfer", 0, 0, 10_000)
	_, e = x.transfer(2001)
	wantErr(t, e, store.ErrOverMonthlyLimit)
	if _, e = x.transfer(2000); e != nil {
		t.Fatal(e)
	}
	l, e := x.f.Limits(ctx, x.As("auditor"))
	if e != nil || len(l.Items) != 1 || l.Items[0].PerDay != nil || *l.Items[0].PerMonth != 10_000 || l.Used[0] != (store.Left{Kind: "refund", Today: "100000", Month: "100000"}) || l.Used[1].Today != "10000" {
		t.Fatalf("%+v %v", l, e)
	}
	x.limited("shop", "transfer", 0, 0, 0)
	if _, e = x.transfer(50_000); e != nil {
		t.Fatal(e)
	}
}

func TestLimitsOfARole(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	x.limited("maker", "transfer", 0, 1000, 0)
	x.limited("api_key", "transfer", 200, 0, 0)
	if _, e := x.transfer(1000); e != nil {
		t.Fatal(e)
	}
	_, e := x.transfer(1)
	wantErr(t, e, store.ErrOverDailyLimit)
	other := x.As("maker")
	other.Subject = "another maker"
	if _, e = x.send(other, 1000); e != nil {
		t.Fatal("each person has a limit of their own:", e)
	}
	if _, e = x.send(x.As("owner"), 50_000); e != nil {
		t.Fatal(e)
	}
	_, e = x.send(x.As(identity.KeyRole), 201)
	wantErr(t, e, store.ErrOverPaymentLimit)
	// A plan counts all of its steps, under the role of whoever asked, not of whoever approves.
	step := financial.PlanStep{Type: "payout", RecipientID: x.recipientID(), AmountMinor: 600}
	third := x.As("maker")
	third.Subject = "third maker"
	ask := func(steps ...financial.PlanStep) (store.Plan, error) {
		p, _, e := x.f.CreatePlan(ctx, third, financial.NewPlan{Reason: "Test", Steps: steps}, testdb.Key())
		return p, e
	}
	_, e = ask(step, step)
	wantErr(t, e, store.ErrOverDailyLimit)
	one, e := ask(step)
	if e != nil {
		t.Fatal(e)
	}
	two, e := ask(step)
	if e != nil {
		t.Fatal(e)
	}
	x.approve(one.ID)
	_, e = x.f.DecidePlan(ctx, x.As("checker"), two.ID, "approved", "ok")
	wantErr(t, e, store.ErrOverDailyLimit)
}

func TestALimitNeedsApproval(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	n := int64(100)
	in, key := financial.NewLimit{Limit: financial.Limit{AppliesTo: "shop", Kind: "transfer", PerPayment: &n}, Reason: "Test"}, testdb.Key()
	for _, role := range []string{"checker", "developer", identity.KeyRole} {
		_, _, e := x.f.RequestLimit(ctx, x.As(role), in, testdb.Key())
		wantErr(t, e, store.ErrForbidden)
	}
	q, _, e := x.f.RequestLimit(ctx, x.As("maker"), in, key)
	if e != nil {
		t.Fatal(e)
	}
	if again, replay, e := x.f.RequestLimit(ctx, x.As("maker"), in, key); e != nil || !replay || again.ID != q.ID {
		t.Fatal(again, e)
	}
	_, _, e = x.f.RequestLimit(ctx, x.As("owner"), in, testdb.Key())
	wantErr(t, e, store.ErrConflict) // one waits already
	if _, e = x.transfer(101); e != nil {
		t.Fatal("it does not count yet:", e)
	}
	_, e = x.f.DecideLimit(ctx, x.As("maker"), q.ID, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	for range 2 {
		if q, e = x.f.DecideLimit(ctx, x.As("checker"), q.ID, "rejected", "no"); e != nil || q.State != "rejected" {
			t.Fatal(q, e)
		}
	}
	_, e = x.f.DecideLimit(ctx, x.As("checker"), q.ID, "approved", "ok")
	wantErr(t, e, store.ErrConflict)
	x.limited("shop", "transfer", 100, 0, 0)
	// The database keeps to it, whatever the program does.
	wantCode(t, x.exec(x.api, "insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by) values($1,'sandbox','transfer',101,'NGN',$2,'approval_pending','x')", x.ID, testdb.Key()), raised)
	wantCode(t, x.exec(x.api, "update cufs.limit_requests set per_payment_minor=1000 where tenant_id=$1", x.ID), denied)
	wantCode(t, x.exec(x.migrator, "update cufs.limit_requests set per_payment_minor=1000 where state='approved'"), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.limit_requests set state='approved',decided_at=now() where state='rejected'"), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.limit_requests"), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.intents set maker_role='owner'"), raised)
	wantCode(t, x.exec(testdb.Worker(t), "select 1 from cufs.limit_requests"), denied)
	wantCode(t, x.exec(x.api, "select cufs.recheck_execution($1,$2)", x.ID, q.ID), denied)
}

// Many at the same moment: together they still stay under the limit.
func TestALimitAtTheSameMoment(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	x.limited("shop", "transfer", 0, 3000, 0)
	results := make(chan error, parallel)
	for range parallel {
		go func() { _, e := x.transfer(1000); results <- e }()
	}
	passed := 0
	for range parallel {
		if e := <-results; e == nil {
			passed++
		} else if !errors.Is(e, store.ErrOverDailyLimit) {
			t.Error(e)
		}
	}
	if passed != 3 {
		t.Fatal(passed)
	}
}

func TestPermissionIsCheckedAgainBeforeMoneyLeaves(t *testing.T) {
	admin := func(x fixture, q string, args ...any) {
		x.t.Helper()
		if _, e := x.migrator.Exec(ctx, q, args...); e != nil {
			x.t.Fatal(e)
		}
	}
	for name, c := range map[string]struct {
		change func(fixture, string)
		why    string
	}{
		"nothing changed": {func(fixture, string) {}, ""},
		"approver left": {func(x fixture, _ string) {
			admin(x, "update cufs.memberships set active=false where tenant_id=$1 and subject='checker'", x.ID)
		}, "The person who approved it may not approve any more"},
		"approver has another role": {func(x fixture, _ string) {
			admin(x, "update cufs.memberships set role='maker' where tenant_id=$1 and subject='checker'", x.ID)
		}, "The person who approved it may not approve any more"},
		"approver became owner": {func(x fixture, _ string) {
			admin(x, "update cufs.memberships set role='owner' where tenant_id=$1 and subject='checker'", x.ID)
		}, ""},
		"somebody else left": {func(x fixture, _ string) {
			admin(x, "update cufs.memberships set active=false where tenant_id=$1 and subject='maker'", x.ID)
		}, ""},
		"shop closed":     {func(x fixture, _ string) { admin(x, "update cufs.tenants set active=false where id=$1", x.ID) }, "The shop is closed"},
		"lower limit":     {func(x fixture, _ string) { x.limited("shop", "transfer", 999, 0, 0) }, "It is over a limit that was set after the approval"},
		"same limit":      {func(x fixture, _ string) { x.limited("shop", "transfer", 1000, 1000, 1000) }, ""},
		"recipient ended": {func(x fixture, r string) { _, e := x.f.DisableRecipient(ctx, x.As("maker"), r); wantErr(x.t, e, nil) }, "The recipient was disabled"},
	} {
		t.Run(name, func(t *testing.T) {
			x := setup(t)
			x.fund(5000)
			in := intent("transfer")
			in.AmountMinor, in.RecipientID = 1000, x.recipientID()
			i, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
			if e != nil {
				t.Fatal(e)
			}
			x.decide(i.ID, "approved")
			c.change(x, in.RecipientID)
			run := testdb.Executions(t)
			_, e = run.Begin(ctx, x.ID, i.ID, time.Minute)
			if c.why == "" {
				if e != nil {
					t.Fatal(e)
				}
				if e = run.Finish(ctx, x.ID, i.ID, answered(provider.Succeeded)); e != nil {
					t.Fatal(e)
				}
				x.wantState(i.ID, "succeeded")
				return
			}
			wantErr(t, e, store.ErrNotFound)
			if got := x.wantState(i.ID, "failed"); got.FailureReason != c.why {
				t.Fatal(got.FailureReason)
			}
			x.wantMoney("5000", "5000", "0")
			_, e = run.Begin(ctx, x.ID, i.ID, time.Minute)
			wantErr(t, e, store.ErrNotFound)
			var events int
			if e = store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, "select count(*) from cufs.outbox where aggregate_id=$1 and event_type='intent.failed'", i.ID).Scan(&events)
			}); e != nil || events != 1 {
				t.Fatal(events, e)
			}
		})
	}
	// A request that waits for approval is checked too, and once money is on its way nothing stops it halfway.
	x := setup(t)
	x.fund(5000)
	waiting, e := x.transfer(1000)
	if e != nil {
		t.Fatal(e)
	}
	sent, e := x.transfer(1000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(sent, "approved")
	run := testdb.Executions(t)
	if _, e = run.Begin(ctx, x.ID, sent, 0); e != nil {
		t.Fatal(e)
	}
	x.limited("shop", "transfer", 999, 0, 0)
	_, e = x.f.Decide(ctx, x.As("checker"), waiting, "approved", "ok")
	wantErr(t, e, store.ErrOverPaymentLimit)
	if again, e := run.Begin(ctx, x.ID, sent, time.Minute); e != nil || again.Attempts != 2 {
		t.Fatal(again, e)
	}
	x.decide(waiting, "rejected")
}

// What CosmicForge allows at most counts whatever the shop decides.
func TestTheMaximumOfCosmicForge(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	n := func(v int64) *int64 { return &v }
	m := store.Merchants{Pool: x.migrator}
	set := func(payment, day, month *int64) {
		t.Helper()
		if e := m.SetMaximum(ctx, x.ID, financial.Maximum{Kind: "transfer", PerPayment: payment, PerDay: day, PerMonth: month}, "Test"); e != nil {
			t.Fatal(e)
		}
	}
	set(n(1000), n(2000), nil)
	x.limited("shop", "transfer", 500_000, 0, 0) // a shop cannot allow itself more
	_, e := x.send(x.As("owner"), 1001)
	wantErr(t, e, store.ErrOverPaymentLimit)
	for range 2 {
		if _, e = x.transfer(1000); e != nil {
			t.Fatal(e)
		}
	}
	_, e = x.transfer(1)
	wantErr(t, e, store.ErrOverDailyLimit)
	l, e := x.f.Limits(ctx, x.As("auditor"))
	if e != nil || len(l.Maximum) != 1 || *l.Maximum[0].PerDay != 2000 || l.Maximum[0].PerMonth != nil {
		t.Fatalf("%+v %v", l, e)
	}
	// Another shop does not see it, and nothing but the operator command can change it.
	other := setup(t)
	if l, e = other.f.Limits(ctx, other.As("owner")); e != nil || len(l.Maximum) != 0 {
		t.Fatalf("%+v %v", l, e)
	}
	wantCode(t, x.exec(x.api, "insert into cufs.limit_maximums(tenant_id,kind,reason) values($1,'transfer','x')", x.ID), denied)
	wantCode(t, x.exec(x.migrator, "update cufs.limit_maximums set per_day_minor=null where tenant_id=$1", x.ID), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.limit_maximums where tenant_id=$1", x.ID), raised)
	if m.SetMaximum(ctx, x.ID, financial.Maximum{Kind: "transfer", PerPayment: n(2), PerDay: n(1)}, "Test") == nil {
		t.Fatal("a day under a payment")
	}
	if m.SetMaximum(ctx, "nobody", financial.Maximum{Kind: "transfer"}, "Test") == nil {
		t.Fatal("not a shop")
	}
	// What is for every shop counts for a shop without its own. Rolled back, so that no other test notices.
	undo := errors.New("undo")
	e = store.Scoped(ctx, x.migrator, other.ID, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "insert into cufs.limit_maximums(kind,per_payment_minor,reason) values('transfer',50,'Test')"); e != nil {
			return e
		}
		var which *string
		if e := tx.QueryRow(ctx, "select cufs.over_limit($1,'sandbox','a','owner','transfer',51,now(),null)", other.ID).Scan(&which); e != nil || which == nil || *which != "payment" {
			t.Error(which, e)
		}
		if e := store.Scope(ctx, tx, x.ID); e != nil {
			return e
		}
		if e := tx.QueryRow(ctx, "select cufs.over_limit($1,'sandbox','a','owner','transfer',51,now()-interval '70 days',null)", x.ID).Scan(&which); e != nil {
			return e
		}
		if which != nil && *which == "payment" {
			t.Error("its own maximum replaces the one for all")
		}
		return undo
	})
	wantErr(t, e, undo)
	set(nil, nil, nil)
	if _, e = x.transfer(100_000); e != nil {
		t.Fatal(e)
	}
}
