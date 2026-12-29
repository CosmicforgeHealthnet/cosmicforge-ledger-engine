package store_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func (x fixture) plan(steps ...financial.PlanStep) (store.Plan, error) {
	out, _, e := x.f.CreatePlan(ctx, x.As("maker"), financial.NewPlan{Reason: "Visit", Steps: steps}, testdb.Key())
	return out, e
}
func (x fixture) approve(id string) store.Plan {
	x.t.Helper()
	out, e := x.f.DecidePlan(ctx, x.As("checker"), id, "approved", "ok")
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}

type step struct {
	State    string
	EntryID  string `json:"entry_id"`
	IntentID string `json:"intent_id"`
}

func stepsOf(t *testing.T, p store.Plan) (out []step, states string) {
	t.Helper()
	if e := json.Unmarshal(p.Steps, &out); e != nil {
		t.Fatal(e)
	}
	for _, s := range out {
		states += " " + s.State
	}
	return out, strings.TrimSpace(states)
}

func TestAPlanHoldsItsMoneyOnceApproved(t *testing.T) {
	x := setup(t)
	pay, doctor := x.fund(1_000_000), x.recipientID()
	split := financial.PlanStep{Type: "split", PaymentID: pay, Shares: []financial.Share{to(doctor, 700_000)}}
	payout := financial.PlanStep{Type: "payout", RecipientID: doctor, FromShares: true, AmountMinor: 700_000}
	refund := financial.PlanStep{Type: "refund", PaymentID: pay, AmountMinor: 200_000}
	// What cannot work is refused before anybody approves it, and leaves nothing behind.
	big, more, much := payout, refund, split
	big.AmountMinor, more.AmountMinor = 700_001, 300_001
	much.Shares = []financial.Share{to(doctor, 1_000_001)}
	for want, steps := range map[error][]financial.PlanStep{
		store.ErrNotEnoughFunds: {split, big}, store.ErrRefundExceedsPayment: {split, payout, {Type: "refund", PaymentID: pay, AmountMinor: 1_000_001}},
		store.ErrSharesExceedPayment: {much}, store.ErrRecipientNotFound: {{Type: "payout", RecipientID: pay, AmountMinor: 1}}, store.ErrInvalid: {refund, payout}} {
		_, e := x.plan(steps...)
		wantErr(t, e, want)
	}
	x.wantCounts(map[string]int{"plans": 0, "plan_steps": 0, "postings": 0})
	x.wantMoney("1000000", "1000000", "0")

	in, key := financial.NewPlan{Reference: "VISIT-" + testdb.Key(), Reason: "Visit", Steps: []financial.PlanStep{split, payout, refund}}, testdb.Key()
	p, replay, e := x.f.CreatePlan(ctx, x.As("maker"), in, key)
	if e != nil || replay || p.State != "approval_pending" || p.Reference != in.Reference {
		t.Fatalf("%+v %v", p, e)
	}
	x.wantMoney("1000000", "1000000", "0")
	again, replay, e := x.f.CreatePlan(ctx, x.As("maker"), in, key)
	if e != nil || !replay || again.ID != p.ID {
		t.Fatal(again, e)
	}
	_, _, e = x.f.CreatePlan(ctx, x.As("maker"), in, testdb.Key())
	wantErr(t, e, store.ErrConflict) // the reference is taken
	in.Reason = "Other"
	_, _, e = x.f.CreatePlan(ctx, x.As("maker"), in, key)
	wantErr(t, e, store.ErrConflict)
	_, _, e = x.f.CreatePlan(ctx, x.As("checker"), in, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	for role, want := range map[string]error{"maker": store.ErrForbidden, identity.KeyRole: store.ErrForbidden} {
		_, e = x.f.DecidePlan(ctx, x.As(role), p.ID, "approved", "ok")
		wantErr(t, e, want)
	}

	p = x.approve(p.ID)
	steps, states := stepsOf(t, p)
	if p.State != "running" || states != "done running waiting" || steps[0].EntryID == "" {
		t.Fatal(p.State, states)
	}
	x.wantReceiver(doctor, "700000", "0", "0", "700000")
	x.wantMoney("300000", "100000", "200000")
	if same, e := x.f.DecidePlan(ctx, x.As("checker"), p.ID, "approved", "ok"); e != nil || same.State != "running" {
		t.Fatal(same, e)
	}
	_, e = x.f.DecidePlan(ctx, x.As("checker"), p.ID, "rejected", "ok")
	wantErr(t, e, store.ErrConflict)

	// The refund cannot be sent before its turn, and nobody looks for it.
	run := testdb.Executions(t)
	_, e = run.Begin(ctx, x.ID, steps[2].IntentID, time.Minute)
	wantCode(t, e, raised)
	stalled, e := run.Stalled(ctx, -time.Hour, 100_000)
	if e != nil {
		t.Fatal(e)
	}
	found := map[string]bool{}
	for _, s := range stalled {
		found[s.IntentID] = true
	}
	if !found[steps[1].IntentID] || found[steps[2].IntentID] {
		t.Fatal("only the running step can be stalled")
	}

	// The database refuses a plan that says something else than what happened.
	for _, q := range []string{"update cufs.plans set state='succeeded' where id=$1", "update cufs.plan_steps set state='done' where plan_id=$1 and step=2", "update cufs.plan_steps set state='failed' where plan_id=$1 and step=2",
		"update cufs.plan_steps set state='undone' where plan_id=$1 and step=1", "update cufs.plan_steps set state='undoing' where plan_id=$1 and step=3", "update cufs.plan_steps set intent_id=gen_random_uuid() where plan_id=$1 and step=2",
		"insert into cufs.plan_steps(tenant_id,mode,plan_id,step,kind,amount_minor,recipient_id) select tenant_id,mode,plan_id,4,'payout',1,recipient_id from cufs.plan_steps where plan_id=$1 and step=2"} {
		if e = x.exec(x.api, q, p.ID); testdb.Code(e) != raised {
			t.Errorf("%s: %v", q, e)
		}
	}
	wantCode(t, x.exec(x.migrator, "update cufs.plans set reason='x' where id=$1", p.ID), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.plan_steps set amount_minor=1 where plan_id=$1", p.ID), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.plan_steps where plan_id=$1", p.ID), raised)
	wantCode(t, x.exec(x.api, "update cufs.plan_steps set undo_failure='x' where plan_id=$1", p.ID), denied)
	for _, q := range []string{"select * from cufs.advance_plan($1,$2)", "select * from cufs.begin_undo($1,$2,1,'1 minute')", "select cufs.finish_undo($1,$2,1,'succeeded','x','y','')"} {
		wantCode(t, x.exec(x.api, q, x.ID, p.ID), denied)
	}
	wantCode(t, x.exec(run.Pool, "select 1 from cufs.plans"), denied)
	// An undo that nobody asked for changes nothing, and another shop's plan cannot be reached.
	_, e = run.BeginUndo(ctx, x.ID, p.ID, 2, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	other := testdb.NewTenant(t, x.migrator)
	e = store.Scoped(ctx, run.Pool, other.ID, func(tx pgx.Tx) error {
		next, e := run.Advance(ctx, tx, other.ID, p.ID)
		if e == nil && next != (store.Next{}) {
			t.Error("another shop moved it", next)
		}
		return e
	})
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.f.Plan(ctx, other.As("owner"), p.ID)
	wantErr(t, e, store.ErrNotFound)
}

func TestAPlanIsDecidedOnce(t *testing.T) {
	x := setup(t)
	pay := x.fund(1000)
	tax := financial.PlanStep{Type: "split", PaymentID: pay, Shares: []financial.Share{{To: "tax", AmountMinor: 600}}}
	first, e := x.plan(tax)
	if e != nil {
		t.Fatal(e)
	}
	second, e := x.plan(tax)
	if e != nil {
		t.Fatal(e)
	}
	third, e := x.plan(tax)
	if e != nil {
		t.Fatal(e)
	}
	// Splits only: everything happens with the approval.
	if p := x.approve(first.ID); p.State != "succeeded" {
		t.Fatalf("%+v", p)
	}
	x.wantBooks(map[string]string{financial.Clearing: "1000", financial.Merchant: "400", financial.Tax: "600"})
	// The money went to the first plan meanwhile. Nothing of the second one happens.
	_, e = x.f.DecidePlan(ctx, x.As("checker"), second.ID, "approved", "ok")
	wantErr(t, e, store.ErrSharesExceedPayment)
	if p, e := x.f.DecidePlan(ctx, x.As("checker"), third.ID, "rejected", "No"); e != nil || p.State != "rejected" || *p.DecisionReason != "No" {
		t.Fatalf("%+v %v", p, e)
	}
	for state, want := range map[string]int{"": 3, "approval_pending": 1, "rejected": 1, "succeeded": 1, "running": 0} {
		list, total, e := x.f.Plans(ctx, x.As("auditor"), state, 10, 0)
		if e != nil || total != want || len(list) != want {
			t.Errorf("%q: %d %v", state, total, e)
		}
	}
}

// Two people decide at the same moment: the steps still happen once.
func TestAPlanIsApprovedOnceAtTheSameMoment(t *testing.T) {
	x := setup(t)
	p, e := x.plan(financial.PlanStep{Type: "payout", RecipientID: x.recipientID(), AmountMinor: 600})
	wantErr(t, e, store.ErrNotEnoughFunds)
	x.fund(1000)
	if p, e = x.plan(financial.PlanStep{Type: "payout", RecipientID: x.recipientID(), AmountMinor: 600}); e != nil {
		t.Fatal(e)
	}
	results := make(chan error, parallel)
	for range parallel {
		go func() { _, e := x.f.DecidePlan(ctx, x.As("checker"), p.ID, "approved", "ok"); results <- e }()
	}
	for range parallel {
		if e := <-results; e != nil {
			t.Error(e)
		}
	}
	x.wantMoney("1000", "400", "600")
}

// The shop asked by itself to take a share back while the plan was running: that stays theirs to decide.
func TestAPlanDoesNotReverseTwice(t *testing.T) {
	x := setup(t)
	pay := x.fund(100_000)
	p, e := x.plan(financial.PlanStep{Type: "split", PaymentID: pay, Shares: []financial.Share{{To: "tax", AmountMinor: 5000}}},
		financial.PlanStep{Type: "split", PaymentID: pay, Shares: []financial.Share{{To: "reserve", AmountMinor: 3000}}},
		financial.PlanStep{Type: "payout", RecipientID: x.recipientID(), AmountMinor: 1000})
	if e != nil {
		t.Fatal(e)
	}
	steps, _ := stepsOf(t, x.approve(p.ID))
	x.change("maker", "reversal", steps[0].EntryID, 0)
	if _, e = x.ask("maker", "reversal", steps[1].EntryID, 0); e != nil {
		t.Fatal(e)
	}
	run := testdb.Executions(t)
	if _, e = run.Begin(ctx, x.ID, steps[2].IntentID, time.Minute); e != nil {
		t.Fatal(e)
	}
	if e = run.Finish(ctx, x.ID, steps[2].IntentID, answered(provider.Failed)); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if e = store.Scoped(ctx, run.Pool, x.ID, func(tx pgx.Tx) error { _, e := run.Advance(ctx, tx, x.ID, steps[2].IntentID); return e }); e != nil {
			t.Fatal(e)
		}
	}
	p, e = x.f.Plan(ctx, x.As("auditor"), p.ID)
	if _, states := stepsOf(t, p); e != nil || p.State != "needs_attention" || states != "undone undo_failed failed" {
		t.Fatal(p.State, states, e)
	}
	x.wantBooks(map[string]string{financial.Clearing: "100000", financial.Merchant: "97000", financial.Reserve: "3000"})
}
