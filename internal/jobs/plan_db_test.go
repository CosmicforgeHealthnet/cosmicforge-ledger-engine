package jobs_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func (w *world) recipient() string {
	w.t.Helper()
	r, _, e := w.finance.CreateRecipient(w.ctx, w.as(person{id: "maker"}, "maker"), store.NewRecipient{Bank: banks.List[0], Holder: "ADA TEST", Last4: "4821", Reference: testdb.Key()})
	if e != nil {
		w.t.Fatal(e)
	}
	return r.ID
}

// plan asks for a plan, which another person approves.
func (w *world) plan(maker person, steps ...financial.PlanStep) store.Plan {
	w.t.Helper()
	p, _, e := w.finance.CreatePlan(w.ctx, w.as(maker, "maker"), financial.NewPlan{Reason: "Visit", Steps: steps}, testdb.Key())
	if e == nil {
		p, e = w.finance.DecidePlan(w.ctx, w.as(person{id: "checker"}, "checker"), p.ID, "approved", "ok")
	}
	if e != nil {
		w.t.Fatal(e)
	}
	return p
}

type planStep struct {
	State       string
	IntentID    string `json:"intent_id"`
	Failure     string `json:"failure_reason"`
	UndoFailure string `json:"undo_failure"`
}

// look gives the state of a plan, followed by the states of its steps.
func (w *world) look(id string) (string, []planStep) {
	w.t.Helper()
	p, e := w.finance.Plan(w.ctx, w.as(person{id: "reader"}, "owner"), id)
	var steps []planStep
	if e == nil {
		e = json.Unmarshal(p.Steps, &steps)
	}
	if e != nil {
		w.t.Fatal(e)
	}
	out := p.State + ":"
	for _, s := range steps {
		out += " " + s.State
	}
	return out, steps
}
func (w *world) ends(id, want string) []planStep {
	w.t.Helper()
	w.wait("the plan ends", func() bool {
		s, _ := w.look(id)
		return !strings.HasPrefix(s, "running") && !strings.HasPrefix(s, "undoing")
	})
	got, steps := w.look(id)
	if got != want {
		w.t.Fatalf("%s, want %s: %+v", got, want, steps)
	}
	return steps
}

// has checks the shop's money and what a recipient still gets from shares.
func (w *world) has(recipient, shop, shares string) {
	w.t.Helper()
	reader := w.as(person{id: "reader"}, "owner")
	b, e := w.finance.Balance(w.ctx, reader)
	if e != nil || b.PayableMinor != shop || b.Held != "0" {
		w.t.Fatalf("%+v %v", b, e)
	}
	r, e := w.finance.ReceiverBalance(w.ctx, reader, recipient)
	if e != nil || r.Total != shares || r.Held != "0" {
		w.t.Fatalf("%+v %v", r, e)
	}
}
func split(payment, recipient string, amount int64) financial.PlanStep {
	return financial.PlanStep{Type: "split", PaymentID: payment, Shares: []financial.Share{{To: "recipient", RecipientID: recipient, AmountMinor: amount}}}
}
func payout(recipient string, amount int64, shares bool) financial.PlanStep {
	return financial.PlanStep{Type: "payout", RecipientID: recipient, AmountMinor: amount, FromShares: shares}
}

func TestAPlanIsCarriedOutInOrder(t *testing.T) {
	w := newWorld(t)
	w.run()
	pay, doctor := testdb.Fund(t, w.admin, w.shop, 1_000_000), w.recipient()
	p := w.plan(w.member("maker"), split(pay, doctor, 800_000), payout(doctor, 500_000, true), payout(doctor, 300_000, true), financial.PlanStep{Type: "refund", PaymentID: pay, AmountMinor: 50_000})
	steps := w.ends(p.ID, "succeeded: done done done done")
	w.has(doctor, "150000", "0")
	// One after the other: each began only when the one before it had succeeded.
	var ordered bool
	e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		return tx.QueryRow(w.ctx, "select a.finished_at<=b.started_at and b.finished_at<=c.started_at from cufs.executions a,cufs.executions b,cufs.executions c where a.intent_id=$1 and b.intent_id=$2 and c.intent_id=$3",
			steps[1].IntentID, steps[2].IntentID, steps[3].IntentID).Scan(&ordered)
	})
	if e != nil || !ordered {
		t.Fatal(ordered, e)
	}
}

// The second payout is refused: the first one comes back, the split is reversed, and the refund is never sent.
func TestAPlanIsUndone(t *testing.T) {
	w := newWorld(t)
	w.run()
	pay, doctor := testdb.Fund(t, w.admin, w.shop, 1_000_000), w.recipient()
	maker, owner, reader := w.member("maker"), w.member("owner"), w.member("auditor")
	p := w.plan(maker, split(pay, doctor, 800_000), payout(doctor, 300_000, true), payout(doctor, provider.AmountRefused, false), financial.PlanStep{Type: "refund", PaymentID: pay, AmountMinor: 50_000})
	steps := w.ends(p.ID, "undone: undone undone failed skipped")
	if steps[2].Failure == "" || !strings.Contains(steps[3].Failure, "earlier step") {
		t.Fatalf("%+v", steps)
	}
	w.has(doctor, "1000000", "0")
	if s := w.state(steps[3].IntentID); s.State != "failed" {
		t.Fatal(s.State)
	}
	told := func(who person) (n int) {
		for _, m := range w.list(who) {
			if m.Title == "A plan was undone" {
				n++
			}
		}
		return n
	}
	w.wait("both are told", func() bool { return told(maker) == 1 && told(owner) == 1 })
	if told(reader) != 0 {
		t.Fatal("an auditor is not told")
	}
}

// The bank of the recipient keeps the first payout. The rest is still undone where possible, and the plan says that a person must look.
func TestAPlanThatCannotBeUndone(t *testing.T) {
	w := newWorld(t)
	w.run()
	pay, doctor, driver := testdb.Fund(t, w.admin, w.shop, 1_000_000), w.recipient(), w.recipient()
	p := w.plan(w.member("maker"), split(pay, driver, 7_000), split(pay, doctor, provider.AmountKept), payout(doctor, provider.AmountKept, true), payout(driver, 4_000, true), payout(driver, provider.AmountRefused, false))
	steps := w.ends(p.ID, "needs_attention: undone undo_failed undo_failed undone failed")
	if !strings.Contains(steps[1].UndoFailure, "not there") || steps[2].UndoFailure == "" {
		t.Fatalf("%+v", steps)
	}
	w.has(doctor, "989495", "0") // only what the bank kept is missing
	w.has(driver, "989495", "0")
}

func TestAReturnIsNeverAskedTwice(t *testing.T) {
	w := newWorld(t)
	testdb.Fund(t, w.admin, w.shop, 100_000)
	doctor := w.recipient()
	p := w.plan(w.member("maker"), payout(doctor, 3000, false), payout(doctor, 2000, false))
	x := testdb.Executions(t)
	queue, e := jobs.Inserter(w.worker)
	if e != nil {
		t.Fatal(e)
	}
	on := func() (n store.Next) {
		if e := store.Scoped(w.ctx, x.Pool, w.shop, func(tx pgx.Tx) (e error) { n, e = x.Advance(w.ctx, tx, w.shop, p.ID); return e }); e != nil {
			t.Fatal(e)
		}
		return n
	}
	_, steps := w.look(p.ID)
	b := &bank{execute: says(provider.Succeeded, ""), verify: silent}
	if e = w.try(b, steps[0].IntentID); e != nil {
		t.Fatal(e)
	}
	if n := on(); n.Job != "execute" || n.IntentID != steps[1].IntentID {
		t.Fatalf("%+v", n)
	}
	b.execute = says(provider.Failed, "Closed")
	if e = w.try(b, steps[1].IntentID); e != nil {
		t.Fatal(e)
	}
	for range 2 { // asked again, the answer is the same
		if n := on(); n.Job != "undo" || n.Step != 1 {
			t.Fatalf("%+v", n)
		}
	}
	back := &bank{execute: silent, verify: silent}
	try := func() error {
		w.t.Helper()
		if e := x.DelayUndo(w.ctx, w.shop, p.ID, 1, 0); e != nil {
			t.Fatal(e)
		}
		u := &jobs.UndoWorker{Executions: x, Client: queue, Provider: back}
		return u.Work(w.ctx, &river.Job[jobs.Undo]{JobRow: &rivertype.JobRow{}, Args: jobs.Undo{TenantID: w.shop, PlanID: p.ID, Step: 1}})
	}
	for range 3 {
		if e = try(); !waits(e) {
			t.Fatal(e)
		}
	}
	if s, _ := w.look(p.ID); back.executes != 1 || back.verifies != 2 || !back.keys[steps[0].IntentID+"-return"] || s != "undoing: undoing failed" {
		t.Fatal(back.executes, back.verifies, back.keys, s)
	}
	// While one worker is at it, another one keeps away.
	if _, e = x.BeginUndo(w.ctx, w.shop, p.ID, 1, 0); e != nil {
		t.Fatal(e)
	}
	w.has(doctor, "97000", "0")
	back.verify = says(provider.Succeeded, "")
	if e = try(); e != nil || back.executes != 1 {
		t.Fatal(e, back.executes)
	}
	if e = try(); e != nil || back.verifies != 3 {
		t.Fatal("finished: the bank is not even asked", e, back.verifies)
	}
	if s, _ := w.look(p.ID); s != "undone: undone failed" {
		t.Fatal(s)
	}
	w.has(doctor, "100000", "0")
}

func TestALostPlanIsPickedUpAgain(t *testing.T) {
	w := newWorld(t)
	testdb.Fund(t, w.admin, w.shop, 100_000)
	doctor := w.recipient()
	p := w.plan(w.member("maker"), payout(doctor, 3000, false), payout(doctor, 2000, false))
	_, steps := w.look(p.ID)
	// The first payout is done, but nobody heard of it.
	if e := w.try(&bank{execute: says(provider.Succeeded, "")}, steps[0].IntentID); e != nil {
		t.Fatal(e)
	}
	w.exec("delete from river_job where kind='cufs_event_observe_v1' and args->'event'->>'tenant_id'=$1", w.shop)
	e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		_, e := tx.Exec(w.ctx, "update cufs.plans set updated_at=now()-interval '1 hour' where id=$1", p.ID)
		return e
	})
	if e != nil {
		t.Fatal(e)
	}
	w.run()
	w.ends(p.ID, "succeeded: done done")
	w.has(doctor, "95000", "0")
}
