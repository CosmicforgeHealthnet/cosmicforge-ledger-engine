package jobs_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

type paid struct {
	State    string
	PayoutID string `json:"payout_id"`
	Failure  string `json:"failure_reason"`
}

// batch asks for payouts to one recipient, which another person approves.
func (w *world) batch(maker person, at *time.Time, amounts ...int64) store.Batch {
	w.t.Helper()
	in, to := financial.NewBatch{Reason: "Weekly pay", SendAt: at}, w.recipient()
	for _, a := range amounts {
		in.Payouts = append(in.Payouts, financial.BatchPayout{RecipientID: to, AmountMinor: a})
	}
	b, _, e := w.finance.CreateBatch(w.ctx, w.as(maker, "maker"), in, testdb.Key())
	if e == nil {
		b, e = w.finance.DecideBatch(w.ctx, w.as(person{id: "checker"}, "checker"), b.ID, "approved", "ok")
	}
	if e != nil {
		w.t.Fatal(e)
	}
	return b
}
func (w *world) seeBatch(id string) (store.Batch, []paid) {
	w.t.Helper()
	b, e := w.finance.Batch(w.ctx, w.as(person{id: "reader"}, "owner"), id)
	var items []paid
	if e == nil {
		e = json.Unmarshal(b.Items, &items)
	}
	if e != nil {
		w.t.Fatal(e)
	}
	return b, items
}

func TestABatchIsSentAndToldOnce(t *testing.T) {
	w := newWorld(t)
	w.run()
	testdb.Fund(t, w.admin, w.shop, 1_000_000)
	maker, owner, checker := w.member("maker"), w.member("owner"), w.member("checker")
	b := w.batch(maker, nil, 1000, provider.AmountRefused, 3000)
	w.wait("the batch is over", func() bool { b, _ := w.seeBatch(b.ID); return b.State == "finished" })
	b, items := w.seeBatch(b.ID)
	if b.Succeeded != 2 || b.Failed != 1 || items[1].State != "failed" || items[1].Failure == "" {
		t.Fatalf("%+v %+v", b, items)
	}
	w.wait("the maker is told", func() bool { return len(w.topic(maker, "decisions")) == 2 && len(w.topic(owner, "decisions")) == 1 })
	w.settled()
	// One message for the batch at each moment, none for each payout.
	if n := len(w.topic(maker, "decisions")); n != 2 {
		t.Fatal("approved and some failed:", n)
	}
	if a, o := len(w.topic(checker, "approvals")), len(w.topic(owner, "approvals")); a > 1 || o > 1 {
		t.Fatal(a, o)
	}
	if n := w.count("select count(*) from cufs.outbox o cross join lateral cufs.batch_webhook(o.tenant_id,o.id) x where o.aggregate_id=$1 and x.data->>'status'='finished' and x.data->>'failed'='1'", b.ID); n != 1 {
		t.Fatal(n)
	}
}

func TestABatchWaitsForItsTime(t *testing.T) {
	w := newWorld(t)
	testdb.Fund(t, w.admin, w.shop, 1_000_000)
	at := time.Now().Add(6 * time.Second)
	b := w.batch(w.member("maker"), &at, 1000, 2000)
	w.run()
	w.wait("the payouts are planned", func() bool {
		return w.count("select count(*) from public.river_job where kind='execute_v1' and state in ('scheduled','available') and args->>'tenant_id'=$1", w.shop) == 2
	})
	if b, items := w.seeBatch(b.ID); time.Now().Before(at) && (b.State != "approved" || items[0].State != "approved") {
		t.Fatalf("%+v", b)
	}
	w.wait("the batch is over", func() bool { b, _ := w.seeBatch(b.ID); return b.State == "finished" })
	if n := w.count("select count(*) from cufs.executions x join cufs.payout_batch_items s on s.intent_id=x.intent_id where s.batch_id=$1 and x.started_at<$2", b.ID, at); n != 0 {
		t.Fatal("sent too early:", n)
	}
}

// Waiting for its time is no alarm. Standing still after it is, and a lost job is picked up again.
func TestABatchThatWaitsIsNoAlarm(t *testing.T) {
	w := newWorld(t)
	testdb.Fund(t, w.admin, w.shop, 1_000_000)
	at := time.Now().Add(48 * time.Hour)
	b := w.batch(w.member("maker"), &at, 1000)
	_, items := w.seeBatch(b.ID)
	id := items[0].PayoutID
	w.past("update cufs.intents set updated_at=now()-interval '2 hours' where id='" + id + "'")
	w.lookNow(0)
	if got := w.alerted(id); len(got) != 0 {
		t.Fatal(got)
	}
	w.scopedExec("alter table cufs.payout_batches disable trigger user; update cufs.payout_batches set created_at=now()-interval '3 hours',send_at=now()-interval '2 hours' where id='" + b.ID + "'; alter table cufs.payout_batches enable trigger user")
	w.lookNow(0)
	if got := w.alerted(id); len(got) != 1 || got[0] != "not_moving" {
		t.Fatal(got)
	}
	lost, e := testdb.Executions(t).Stalled(w.ctx, time.Minute, 100_000)
	found := false
	for _, x := range lost {
		found = found || x.IntentID == id
	}
	if e != nil || !found {
		t.Fatal("nobody would pick it up", e)
	}
}
