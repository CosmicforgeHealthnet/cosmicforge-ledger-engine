package jobs_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// tells delivers a message of a test provider and lets the worker handle it once. It gives what became of the message.
func (o *two) tells(from string, m provider.Message) (string, error) {
	o.t.Helper()
	talks := testdb.Bank(from)
	f := o.finance
	f.Providers, f.QueueMessage = []provider.Provider{{Code: from, Messages: talks}}, nil
	m.EventID, m.Kind = testdb.Key(), provider.AboutRequest
	header, body := talks.Tell(m, time.Now())
	if _, e := f.ReceiveMessage(o.ctx, from, header, body); e != nil {
		o.t.Fatal(e)
	}
	return o.handles(m.EventID)
}
func (o *two) handles(event string) (became string, e error) {
	o.t.Helper()
	x := testdb.Executions(o.t)
	client, e := jobs.Inserter(o.worker)
	if e != nil {
		o.t.Fatal(e)
	}
	var id string
	if e = o.admin.QueryRow(o.ctx, "select id::text from cufs.provider_messages where event_id=$1", event).Scan(&id); e != nil {
		o.t.Fatal(e)
	}
	w := &jobs.MessageWorker{Pool: o.worker, Execute: &jobs.ExecuteWorker{Executions: x, Provider: o.bank}, Settle: &jobs.SettleWorker{Executions: x, Provider: o.bank},
		Undo: &jobs.UndoWorker{Executions: x, Client: client, Provider: o.bank}}
	done := w.Work(o.ctx, &river.Job[jobs.Message]{JobRow: &rivertype.JobRow{}, Args: jobs.Message{ID: id}})
	if e = o.admin.QueryRow(o.ctx, "select state||coalesce(' '||why,'') from cufs.provider_messages where id=$1", id).Scan(&became); e != nil {
		o.t.Fatal(e)
	}
	return became, done
}
func (o *two) want(from string, m provider.Message, want string) {
	o.t.Helper()
	if got, e := o.tells(from, m); e != nil || got != want {
		o.t.Fatal(got, e)
	}
}

func TestAMessageBringsTheAnswerSooner(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.a.execute, o.a.verify = silent, silent
	o.goes(i.ID, true)
	told := provider.Message{About: i.ID, Status: provider.Succeeded, AmountMinor: i.AmountMinor, Currency: "NGN"}
	// Somebody may be asking at this moment: the message waits for that.
	o.next(i.ID, "30 seconds")
	got, e := o.tells("test_a", told)
	if !waits(e) || got != "received" || o.a.verifies != 0 {
		t.Fatal(got, e, o.a.verifies)
	}
	// It looks again soon, because whoever asks is mostly done long before their minute is over.
	var again *rivertype.JobSnoozeError
	if errors.As(e, &again); again.Duration > 5*time.Second {
		t.Fatal(again.Duration)
	}
	// Its word is not enough: without an answer from the bank nothing is booked.
	o.next(i.ID, "1 hour")
	o.want("test_a", told, "done")
	if o.a.verifies != 1 || o.state(i.ID).State != "processing" {
		t.Fatal(o.a.verifies, o.state(i.ID).State)
	}
	o.next(i.ID, "1 hour")
	o.a.verify = by("test_a", provider.Succeeded)
	o.want("test_a", told, "done")
	o.done(i.ID, "test_a")
	o.sent(1, 0)
	// Again, late, or in the wrong order: nothing happens twice.
	o.want("test_a", told, "done")
	o.want("test_a", provider.Message{About: i.ID, Status: provider.Unknown}, "done")
	o.done(i.ID, "test_a")
	if o.a.verifies != 2 {
		t.Fatal(o.a.verifies)
	}
	o.want("test_a", provider.Message{About: i.ID, Status: provider.Failed}, "set_aside contradiction")
	o.done(i.ID, "test_a")
}
func (o *two) next(id, in string) {
	o.t.Helper()
	if e := store.Scoped(o.ctx, o.admin, o.shop, func(tx pgx.Tx) error {
		_, e := tx.Exec(o.ctx, "update cufs.executions set next_try_at=now()+$2::text::interval where intent_id=$1", id, in)
		return e
	}); e != nil {
		o.t.Fatal(e)
	}
}

func TestAMessageThatFitsNoRequest(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.a.execute, o.a.verify = silent, by("test_a", provider.NotFound)
	o.goes(i.ID, true)
	o.want("test_a", provider.Message{About: "never sent", Status: provider.Succeeded}, "set_aside unknown_request")
	// Another provider knows nothing about it, whatever it says.
	o.want("test_b", provider.Message{About: i.ID, Status: provider.Succeeded}, "set_aside unknown_request")
	o.want("test_a", provider.Message{About: i.ID, Status: provider.Succeeded, AmountMinor: 1}, "set_aside wrong_amount")
	o.want("test_a", provider.Message{About: i.ID, Status: provider.Succeeded, Currency: "USD"}, "set_aside wrong_currency")
	o.sent(1, 0)
	// It never came to the first one, so the second one carried it out. Then the first one says that it did, too.
	o.set("test_a", "draining")
	o.goes(i.ID, true)
	o.aged(i.ID)
	o.goes(i.ID, false)
	o.done(i.ID, "test_b")
	o.want("test_a", provider.Message{About: i.ID, Status: provider.Succeeded}, "set_aside moved_request")
	o.done(i.ID, "test_b")
}

func TestAMessageAboutASettlement(t *testing.T) {
	o := newTwo(t)
	owner := o.member("owner")
	o.account(owner)
	s := o.settling(owner, 1000, "1000")
	o.a.execute, o.a.verify = silent, silent
	if e := o.settle(o.bank, s.ID); !waits(e) {
		t.Fatal(e)
	}
	if e := testdb.Executions(t).DelaySettlement(o.ctx, o.shop, s.ID, time.Hour); e != nil {
		t.Fatal(e)
	}
	o.a.verify = by("test_a", provider.Succeeded)
	o.want("test_a", provider.Message{About: s.ID, Status: provider.Succeeded}, "done")
	if got := o.settlement(s.ID); got.State != "paid" || o.a.executes != 1 {
		t.Fatal(got.State, o.a.executes)
	}
}

func TestAMessageAboutAReturn(t *testing.T) {
	o := newTwo(t)
	testdb.Fund(t, o.admin, o.shop, 100_000)
	doctor := o.recipient()
	p := o.plan(o.member("maker"), payout(doctor, 3000, false), payout(doctor, 2000, false))
	x := testdb.Executions(t)
	on := func() {
		if e := store.Scoped(o.ctx, x.Pool, o.shop, func(tx pgx.Tx) error { _, e := x.Advance(o.ctx, tx, o.shop, p.ID); return e }); e != nil {
			t.Fatal(e)
		}
	}
	_, steps := o.look(p.ID)
	o.goes(steps[0].IntentID, false)
	on()
	o.a.execute = by("test_a", provider.Failed)
	o.goes(steps[1].IntentID, false)
	on()
	o.a.execute, o.a.verify = silent, silent
	client, e := jobs.Inserter(o.worker)
	if e != nil {
		t.Fatal(e)
	}
	u := &jobs.UndoWorker{Executions: x, Client: client, Provider: o.bank}
	if e = u.Work(o.ctx, &river.Job[jobs.Undo]{JobRow: &rivertype.JobRow{}, Args: jobs.Undo{TenantID: o.shop, PlanID: p.ID, Step: 1}}); !waits(e) {
		t.Fatal(e)
	}
	if e = x.DelayUndo(o.ctx, o.shop, p.ID, 1, time.Hour); e != nil {
		t.Fatal(e)
	}
	o.a.verify = by("test_a", provider.Succeeded)
	o.want("test_a", provider.Message{About: steps[0].IntentID + "-return", Status: provider.Succeeded}, "done")
	if s, _ := o.look(p.ID); s != "undone: undone failed" {
		t.Fatal(s)
	}
}

// The whole way, as the API and the worker do it: signed, saved, queued, asked, booked.
func TestTheWorkerHandlesMessages(t *testing.T) {
	w := newWorld(t)
	maker := w.member("maker")
	paid := w.create(maker, "maker", "payment").ID
	w.confirm(paid)
	made, _, e := w.finance.Create(w.ctx, w.as(maker, "maker"), financial.CreateIntent{Kind: "refund", AmountMinor: provider.AmountLateSuccess, Currency: "NGN", Reference: testdb.Key(), PaymentID: paid}, testdb.Key())
	if e != nil {
		t.Fatal(e)
	}
	i, event := made.ID, testdb.Key()
	w.decide(w.member("checker"), i, "approved")
	w.run()
	w.wait("the bank was asked", func() bool { return w.state(i).State == "processing" })
	header, body := testdb.Bank("simulator").Tell(provider.Message{EventID: event, Kind: provider.AboutRequest, About: i, Status: provider.Succeeded}, time.Now())
	if _, e := w.finance.ReceiveMessage(w.ctx, "simulator", header, body); e != nil {
		t.Fatal(e)
	}
	w.wait("the refund succeeds", func() bool { return w.state(i).State == "succeeded" })
	w.wait("the message is handled", func() bool {
		var state string
		e := w.admin.QueryRow(w.ctx, "select state from cufs.provider_messages where event_id=$1", event).Scan(&state)
		return e == nil && state == "done"
	})
}
