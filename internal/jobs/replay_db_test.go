package jobs_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func (w *world) merchants() store.Merchants { return store.Merchants{Pool: w.admin} }
func (w *world) queue() jobs.Publisher {
	w.t.Helper()
	client, e := jobs.Inserter(w.admin)
	if e != nil {
		w.t.Fatal(e)
	}
	return jobs.Publisher{Client: client}
}
func (o *outbox) count() (n int) {
	o.Lock()
	defer o.Unlock()
	for _, x := range o.sent {
		n += len(x)
	}
	return
}
func (w *world) events(record string) []store.RecordEvent {
	w.t.Helper()
	out, e := w.merchants().Events(w.ctx, w.shop, record)
	if e != nil {
		w.t.Fatal(e)
	}
	return out
}
func (w *world) replay(record string) {
	w.t.Helper()
	if n, e := w.merchants().Replay(w.ctx, w.queue(), w.shop, record, "Test"); e != nil || n != len(w.events(record)) {
		w.t.Fatal(n, e)
	}
}

// happens writes an event as the previous release does, without a number, so long ago.
func (w *world) happens(record, kind, ago string) string {
	w.t.Helper()
	var id string
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		return tx.QueryRow(w.ctx, "insert into cufs.outbox(tenant_id,mode,event_type,aggregate_id,version,created_at) values($1,'sandbox',$2,$3,1,now()-$4::text::interval) returning id::text", w.shop, kind, record, ago).Scan(&id)
	}); e != nil {
		w.t.Fatal(e)
	}
	return id
}
func (w *world) handle(record, kind, id string) error {
	w.t.Helper()
	client, e := jobs.Inserter(w.worker)
	if e != nil {
		w.t.Fatal(e)
	}
	x := &jobs.Worker{Pool: w.worker, Queue: client}
	return x.Work(w.ctx, &river.Job[jobs.Deliver]{JobRow: &rivertype.JobRow{}, Args: jobs.Deliver{Event: events.Event{ID: id, TenantID: w.shop, Mode: "sandbox", Type: kind, AggregateID: record, Version: 1}}})
}

func TestEventsOfOneRecordKeepTheirOrder(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	all := w.events(i.ID)
	if len(all) < 2 || all[len(all)-1].Type != "intent.approved" {
		t.Fatal(all)
	}
	for n, ev := range all {
		if ev.Sequence != int64(n+1) || ev.HandledAt != nil {
			t.Fatal(all)
		}
	}
	first, last := all[0], all[len(all)-1]
	if e := w.handle(i.ID, last.Type, last.ID); !waits(e) || w.events(i.ID)[len(all)-1].HandledAt != nil {
		t.Fatal("handled before the one that happened earlier", e)
	}
	for _, ev := range all {
		if e := w.handle(i.ID, ev.Type, ev.ID); e != nil {
			t.Fatal(ev, e)
		}
	}
	if e := w.handle(i.ID, first.Type, first.ID); e != nil { // late and again: nothing changes
		t.Fatal(e)
	}
	// Another record does not wait for this one, and neither does anything after a minute.
	other := w.approved()
	if e := w.handle(other.ID, "intent.created", w.events(other.ID)[0].ID); e != nil {
		t.Fatal(e)
	}
	record := w.create(w.member("maker"), "maker", "payment").ID
	w.happens(record, "test.lost", "2 minutes")
	recent := w.happens(record, "test.recent", "0")
	if e := w.handle(record, "test.recent", recent); !waits(e) { // the record's own first event is new and was not handled
		t.Fatal(e)
	}
	if e := w.handle(record, "intent.created", w.events(record)[0].ID); e != nil {
		t.Fatal(e)
	}
	if e := w.handle(record, "test.recent", recent); e != nil {
		t.Fatal("money waits for a message that is broken", e)
	}
}

// traces counts everything that handling an event can leave behind.
func (w *world) traces(id string) string {
	w.t.Helper()
	out := ""
	for _, q := range []string{
		"select count(*) from cufs.journal where tenant_id=$1 and $2::uuid is not null",
		"select count(*) from cufs.executions where tenant_id=$1 and intent_id=$2",
		"select count(*) from cufs.notifications where tenant_id=$1 and $2::uuid is not null",
		"select count(*) from cufs.webhook_deliveries where tenant_id=$1 and resource_id=$2",
		"select count(*) from cufs.outbox where tenant_id=$1 and aggregate_id=$2",
	} {
		out += fmt.Sprint(w.count(q, w.shop, id), " ")
	}
	return out + fmt.Sprint(w.count("select count(*) from cufs.provider_requests where key=$1", id))
}

// Handling a finished refund again pays nothing, and tells nobody twice.
func TestReplayingDoesNothingTwice(t *testing.T) {
	w := newWorld(t)
	r, at := newReceiver(t), host()
	w.endpoint("https://"+at+"/x", "refund.succeeded")
	w.runWebhooks(r.client())
	i := w.approved()
	w.wait("the refund succeeds", func() bool { return w.state(i.ID).State == "succeeded" && r.count(at) == 1 })
	w.settled()
	before, mails := w.traces(i.ID), w.mail.count()
	for range 3 {
		w.replay(i.ID)
	}
	w.settled()
	time.Sleep(500 * time.Millisecond) // what an event queues is another job
	if after := w.traces(i.ID); after != before || r.count(at) != 1 || w.mail.count() != mails {
		t.Fatalf("%s became %s, %d webhooks, %d mails were %d", before, after, r.count(at), w.mail.count(), mails)
	}
	_, bodies := r.to(at)
	var told struct{ Sequence int64 }
	if e := json.Unmarshal(bodies[0], &told); e != nil || told.Sequence != int64(len(w.events(i.ID))) {
		t.Fatal("the webhook carries another number", string(bodies[0]))
	}
	if n := w.count("select count(*) from cufs.audit_events where tenant_id=$1 and action='events.replayed' and aggregate_id=$2", w.shop, i.ID); n != 3 {
		t.Fatal("not in the log", n)
	}
}

// An approval whose job was lost is carried out after a replay, once.
func TestAReplayRepairsWhatWasLost(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	rejected := w.create(w.member("maker"), "maker", "transfer")
	w.decide(w.member("checker"), rejected.ID, "rejected")
	w.exec("delete from river_job where args->'event'->>'tenant_id'=$1", w.shop)
	w.run()
	w.settled()
	if s := w.state(i.ID).State; s != "approved" || w.waitingEvents(i.ID) != len(w.events(i.ID)) {
		t.Fatal(s, w.waitingEvents(i.ID))
	}
	w.replay(i.ID)
	w.replay(rejected.ID)
	w.wait("the refund succeeds", func() bool { return w.state(i.ID).State == "succeeded" })
	w.settled()
	if n := w.count("select count(*) from cufs.executions where tenant_id=$1", w.shop); n != 1 || w.state(rejected.ID).State != "rejected" || w.waitingEvents(i.ID) != 0 {
		t.Fatal(n, w.state(rejected.ID).State, w.waitingEvents(i.ID))
	}
	m := w.merchants()
	for _, x := range [][3]string{{w.shop, w.member("").id, "x"}, {testdb.NewTenant(t, w.admin).ID, i.ID, "x"}, {w.shop, i.ID, " "}, {"x", i.ID, "x"}} {
		if n, e := m.Replay(w.ctx, w.queue(), x[0], x[1], x[2]); e == nil || n != 0 {
			t.Error(x, n, e)
		}
	}
}
func (w *world) waitingEvents(record string) (n int) {
	w.t.Helper()
	if e := w.admin.QueryRow(w.ctx, "select count(*) from cufs.unhandled_events('0') where shop_id=$1 and record_id=$2", w.shop, record).Scan(&n); e != nil {
		w.t.Fatal(e)
	}
	return
}

func TestAMessageThatWasSetAsideIsLookedAtAgain(t *testing.T) {
	w := newWorld(t)
	maker := w.member("maker")
	paid := w.create(maker, "maker", "payment").ID
	w.confirm(paid)
	made, _, e := w.finance.Create(w.ctx, w.as(maker, "maker"), financial.CreateIntent{Kind: "refund", AmountMinor: provider.AmountLateSuccess, Currency: "NGN", Reference: testdb.Key(), PaymentID: paid}, testdb.Key())
	if e != nil {
		t.Fatal(e)
	}
	event := testdb.Key()
	tell := func() {
		header, body := testdb.Bank("simulator").Tell(provider.Message{EventID: event, Kind: provider.AboutRequest, About: made.ID, Status: provider.Succeeded}, time.Now())
		if _, e := w.finance.ReceiveMessage(w.ctx, "simulator", header, body); e != nil {
			t.Fatal(e)
		}
	}
	look := func() (id, state string) {
		if e := w.admin.QueryRow(w.ctx, "select id::text,state||coalesce(' '||why,'') from cufs.provider_messages where event_id=$1", event).Scan(&id, &state); e != nil {
			t.Fatal(e)
		}
		return
	}
	w.run()
	tell() // before we sent anything: nobody knows what it is about
	w.wait("it is set aside", func() bool { _, s := look(); return s == "set_aside unknown_request" })
	id, _ := look()
	if e = w.merchants().RetryMessage(w.ctx, w.queue(), id, "Too early"); e != nil {
		t.Fatal(e)
	}
	w.wait("it is looked at again, and is still about nothing", func() bool {
		var again int
		if e := w.admin.QueryRow(w.ctx, "select again from cufs.provider_messages where id=$1", id).Scan(&again); e != nil {
			t.Fatal(e)
		}
		_, s := look()
		return again == 1 && s == "set_aside unknown_request"
	})
	w.decide(w.member("checker"), made.ID, "approved")
	w.wait("the bank was asked", func() bool { return w.state(made.ID).State == "processing" })
	if e = w.merchants().RetryMessage(w.ctx, w.queue(), id, "The request was sent"); e != nil {
		t.Fatal(e)
	}
	w.wait("the refund succeeds", func() bool { _, s := look(); return s == "done" && w.state(made.ID).State == "succeeded" })
	if e = w.merchants().RetryMessage(w.ctx, w.queue(), id, "Again"); e == nil {
		t.Fatal("a message that was handled is opened again")
	}
	if e = w.merchants().RetryMessage(w.ctx, w.queue(), maker.id, "x"); e == nil {
		t.Fatal("no such message")
	}
	var notes int
	if e = w.admin.QueryRow(w.ctx, "select count(*) from cufs.staff_events where action='message.retried' and about=$1 and note like 'Was unknown_request: %'", id).Scan(&notes); e != nil || notes != 2 {
		t.Fatal(notes, e)
	}
}

func TestAMessageIsNotLookedAtForEver(t *testing.T) {
	o := newTwo(t)
	event := testdb.Key()
	header, body := testdb.Bank("simulator").Tell(provider.Message{EventID: event, Kind: provider.AboutRequest, About: "nothing", Status: provider.Succeeded}, time.Now())
	f := o.finance
	f.QueueMessage = nil
	if _, e := f.ReceiveMessage(o.ctx, "simulator", header, body); e != nil {
		t.Fatal(e)
	}
	var id string
	if e := o.admin.QueryRow(o.ctx, "select id::text from cufs.provider_messages where event_id=$1", event).Scan(&id); e != nil {
		t.Fatal(e)
	}
	if e := o.merchants().RetryMessage(o.ctx, o.queue(), id, "x"); e == nil {
		t.Fatal("it is still waiting for its first look")
	}
	stop := errors.New("undo")
	for n := range 21 {
		if got, e := o.handles(event); e != nil || got != "set_aside unknown_request" {
			t.Fatal(got, e)
		}
		e := pgx.BeginFunc(o.ctx, o.admin, func(tx pgx.Tx) error { // without a job: this test is the worker
			_, e := tx.Exec(o.ctx, "select * from cufs.retry_message(null,$1,'x')", id)
			return e
		})
		if (e != nil) != (n == 20) {
			t.Fatal(n, e)
		}
	}
	// Nobody changes what was written down by saying that it is another look.
	for _, sql := range []string{"state='received',why=null,handled_at=null", "again=again+1", "state='done',why=null,again=again+1", "state='received',why=null,handled_at=null,again=again+1,about='x'"} {
		if e := pgx.BeginFunc(o.ctx, o.admin, func(tx pgx.Tx) error {
			if _, e := tx.Exec(o.ctx, "update cufs.provider_messages set "+sql+" where id=$1", id); e != nil {
				return e
			}
			return stop
		}); errors.Is(e, stop) {
			t.Error("changed", sql)
		}
	}
}
