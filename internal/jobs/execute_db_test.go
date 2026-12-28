package jobs_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// bank gives scripted answers and counts what it was asked. It acts on each key once, as a real one must.
type bank struct {
	sync.Mutex
	executes, verifies int
	keys               map[string]bool
	execute, verify    func() (provider.Evidence, error)
}

func (b *bank) Execute(_ context.Context, r provider.Request) (provider.Evidence, error) {
	b.Lock()
	defer b.Unlock()
	b.executes++
	if b.keys == nil {
		b.keys = map[string]bool{}
	}
	b.keys[r.IdempotencyKey] = true
	return b.execute()
}
func (b *bank) Verify(context.Context, provider.Request) (provider.Evidence, error) {
	b.Lock()
	defer b.Unlock()
	b.verifies++
	return b.verify()
}
func says(o provider.Outcome, reason string) func() (provider.Evidence, error) {
	return func() (provider.Evidence, error) {
		return provider.Evidence{Provider: "test", Reference: "ref", Outcome: o, Reason: reason}, nil
	}
}
func silent() (provider.Evidence, error) { return provider.Evidence{}, errors.New("timeout") }

func (w *world) state(id string) (out financial.Intent) {
	w.t.Helper()
	out, e := w.finance.Get(w.ctx, w.as(person{id: "reader"}, "owner"), id)
	if e != nil {
		w.t.Fatal(e)
	}
	return out
}

// try lets the worker have one go at a request, as if its wait were over.
func (w *world) try(b provider.Adapter, id string) error {
	w.t.Helper()
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		_, e := tx.Exec(w.ctx, "update cufs.executions set next_try_at=now() where intent_id=$1 and state='processing'", id)
		return e
	}); e != nil {
		w.t.Fatal(e)
	}
	x := &jobs.ExecuteWorker{Executions: testdb.Executions(w.t), Provider: b}
	return x.Work(w.ctx, &river.Job[jobs.Execute]{JobRow: &rivertype.JobRow{}, Args: jobs.Execute{TenantID: w.shop, IntentID: id}})
}
func (w *world) approved() financial.Intent {
	w.t.Helper()
	i := w.create(w.member("maker"), "maker", "refund")
	w.decide(w.member("checker"), i.ID, "approved")
	return i
}
func waits(e error) bool { var s *rivertype.JobSnoozeError; return errors.As(e, &s) }

func TestAnApprovedRefundIsCarriedOut(t *testing.T) {
	w := newWorld(t)
	w.run()
	i := w.approved()
	w.wait("the refund succeeds", func() bool { return w.state(i.ID).State == "succeeded" })
}

func TestNobodySendsTwice(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	b := &bank{execute: silent, verify: silent}
	for range 3 { // no answer: the money stays held and the request is only asked about
		if e := w.try(b, i.ID); !waits(e) {
			t.Fatal(e)
		}
		if s := w.state(i.ID).State; s != "processing" {
			t.Fatal(s)
		}
	}
	if b.executes != 1 || b.verifies != 2 {
		t.Fatal(b.executes, b.verifies)
	}
	b.verify = says(provider.Succeeded, "")
	if e := w.try(b, i.ID); e != nil || w.state(i.ID).State != "succeeded" || b.executes != 1 {
		t.Fatal(e, b.executes)
	}
	if e := w.try(b, i.ID); e != nil || b.verifies != 3 { // finished: the bank is not even asked
		t.Fatal(e, b.verifies)
	}
}

// The worker stopped after writing "processing" and before sending. The bank never heard of it, so it is sent now.
func TestAWorkerThatStoppedBeforeSending(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	if _, e := testdb.Executions(t).Begin(w.ctx, w.shop, i.ID, 0); e != nil {
		t.Fatal(e)
	}
	b := &bank{execute: says(provider.Succeeded, ""), verify: says(provider.NotFound, "")}
	if e := w.try(b, i.ID); e != nil || b.verifies != 1 || b.executes != 1 || !b.keys[i.ID] || w.state(i.ID).State != "succeeded" {
		t.Fatal(e, b)
	}
}

func TestStrangeAnswersAreNotBelieved(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	b := &bank{execute: says("paid", ""), verify: func() (provider.Evidence, error) {
		return provider.Evidence{Provider: "test", Outcome: provider.Succeeded}, nil // without its reference: no evidence
	}}
	for range 2 {
		if e := w.try(b, i.ID); !waits(e) || w.state(i.ID).State != "processing" {
			t.Fatal(e)
		}
	}
}

func TestARefusalIsToldWithItsReason(t *testing.T) {
	w := newWorld(t)
	r := newReceiver(t)
	at := host()
	w.endpoint("https://"+at+"/hook", "refund.succeeded", "refund.failed")
	owner := w.member("owner")
	i := w.approved()
	b := &bank{execute: says(provider.Failed, strings.Repeat("é", 300))}
	if e := w.try(b, i.ID); e != nil {
		t.Fatal(e)
	}
	if got := w.state(i.ID); got.State != "failed" || len([]rune(got.FailureReason)) != 200 {
		t.Fatalf("%+v", got)
	}
	w.runWebhooks(r.client())
	w.wait("refund.failed", func() bool { return r.count(at) == 1 })
	if _, bodies := r.to(at); !strings.Contains(string(bodies[0]), `"refund.failed"`) || !strings.Contains(string(bodies[0]), `"failure_reason"`) {
		t.Fatalf("%s", bodies[0])
	}
	w.wait("the owner is told", func() bool {
		n := w.topic(owner, "decisions")
		return len(n) == 1 && n[0].Title == "A refund could not be sent"
	})
}

// Approved before this release, or the job was lost: nothing is queued for it, and the worker finds it by itself.
func TestALostJobIsPickedUpAgain(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	w.exec("delete from river_job where kind='cufs_event_observe_v1' and args->'event'->>'aggregate_id'=$1", i.ID)
	w.exec("alter table cufs.intents disable trigger user")
	e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		_, e := tx.Exec(w.ctx, "update cufs.intents set updated_at=now()-interval '1 hour' where id=$1", i.ID)
		return e
	})
	w.exec("alter table cufs.intents enable trigger user")
	if e != nil {
		t.Fatal(e)
	}
	w.run()
	w.wait("the refund succeeds", func() bool { return w.state(i.ID).State == "succeeded" })
}
