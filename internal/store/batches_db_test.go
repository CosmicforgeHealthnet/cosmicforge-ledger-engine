package store_test

import (
	"encoding/json"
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

func pays(recipient string, amounts ...int64) (out []financial.BatchPayout) {
	for _, a := range amounts {
		out = append(out, financial.BatchPayout{RecipientID: recipient, AmountMinor: a})
	}
	return
}
func (x fixture) batch(at *time.Time, payouts ...financial.BatchPayout) (store.Batch, error) {
	out, _, e := x.f.CreateBatch(ctx, x.As("maker"), financial.NewBatch{Reason: "Weekly pay", SendAt: at, Payouts: payouts}, testdb.Key())
	return out, e
}
func (x fixture) approvedBatch(at *time.Time, payouts ...financial.BatchPayout) store.Batch {
	x.t.Helper()
	b, e := x.batch(at, payouts...)
	if e == nil {
		b, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok")
	}
	if e != nil {
		x.t.Fatal(e)
	}
	return b
}

type batchItem struct {
	Item      int
	PayoutID  string `json:"payout_id"`
	Reference string
	State     string
	Failure   string `json:"failure_reason"`
}

func itemsOf(t *testing.T, b store.Batch) (out []batchItem) {
	t.Helper()
	if e := json.Unmarshal(b.Items, &out); e != nil || len(out) != b.Payouts {
		t.Fatal(len(out), e)
	}
	return
}

// ended tells the batch about a result, as the worker does, and says whether it was the last one.
func (x fixture) ended(run store.Executions, intent string) (part, last bool) {
	x.t.Helper()
	e := store.Scoped(ctx, run.Pool, x.ID, func(tx pgx.Tx) error {
		var batch string
		var event *string
		e := tx.QueryRow(ctx, "select batch::text,event::text from cufs.finish_batch($1,$2)", x.ID, intent).Scan(&batch, &event)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		part, last = true, event != nil
		return e
	})
	if e != nil {
		x.t.Fatal(e)
	}
	return
}
func in(d time.Duration) *time.Time { t := time.Now().Add(d); return &t }

func TestABatchHoldsItsMoneyOnceApproved(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	who := x.recipientID()
	// The payout that is the problem is named, and nothing is left behind.
	for _, c := range []struct {
		payouts []financial.BatchPayout
		item    int
		want    error
	}{
		{pays(who, 6000, 4000, 1), 3, store.ErrNotEnoughFunds}, {append(pays(who, 1), pays(x.ID, 1)...), 2, store.ErrRecipientNotFound}, {pays(who, 1, 0), 2, store.ErrInvalid},
		{[]financial.BatchPayout{{RecipientID: who, AmountMinor: 1, FromShares: true}}, 1, store.ErrNotEnoughFunds},
	} {
		_, e := x.batch(nil, c.payouts...)
		var item store.ItemError
		if !errors.As(e, &item) || item.Item != c.item || !errors.Is(e, c.want) {
			t.Errorf("payout %d: %v, want %d: %v", item.Item, e, c.item, c.want)
		}
	}
	for _, at := range []*time.Time{in(-time.Minute), in(financial.MaxAhead + time.Hour)} {
		_, e := x.batch(at, pays(who, 1)...)
		wantErr(t, e, store.ErrSendAt)
	}
	x.wantCounts(map[string]int{"payout_batches": 0, "payout_batch_items": 0})
	before := x.count("intents")

	ask, key := financial.NewBatch{Reference: "PAY-" + testdb.Key(), Reason: "Weekly pay", SendAt: in(time.Hour), Payouts: pays(who, 3000, 2000)}, testdb.Key()
	ask.Payouts[1].Reference = "SECOND-" + testdb.Key()
	b, replay, e := x.f.CreateBatch(ctx, x.As(identity.KeyRole), ask, key)
	if e != nil || replay || b.State != "approval_pending" || b.Payouts != 2 || b.AmountMinor != 5000 || b.Reference != ask.Reference || b.SendAt == nil {
		t.Fatalf("%+v %v", b, e)
	}
	if n := x.count("intents"); n != before {
		t.Fatal("a batch that waits has no requests", n-before)
	}
	x.wantMoney("10000", "10000", "0")
	again, replay, e := x.f.CreateBatch(ctx, x.As(identity.KeyRole), ask, key)
	if e != nil || !replay || again.ID != b.ID {
		t.Fatal(again, e)
	}
	_, _, e = x.f.CreateBatch(ctx, x.As(identity.KeyRole), ask, testdb.Key())
	wantErr(t, e, store.ErrConflict) // the reference is taken
	ask.Reason = "Other"
	_, _, e = x.f.CreateBatch(ctx, x.As(identity.KeyRole), ask, key)
	wantErr(t, e, store.ErrConflict)
	_, _, e = x.f.CreateBatch(ctx, x.As("checker"), ask, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	for _, role := range []string{"maker", identity.KeyRole, "auditor"} {
		_, e = x.f.DecideBatch(ctx, x.As(role), b.ID, "approved", "ok")
		wantErr(t, e, store.ErrForbidden)
	}

	if b, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok"); e != nil || b.State != "approved" {
		t.Fatal(b, e)
	}
	x.wantMoney("10000", "5000", "5000")
	items := itemsOf(t, b)
	if items[0].State != "approved" || items[1].Reference != ask.Payouts[1].Reference {
		t.Fatalf("%+v", items)
	}
	if i := x.wantState(items[1].PayoutID, "approved"); i.BatchID != b.ID || i.SendAt == "" || i.Reason != "Weekly pay" {
		t.Fatalf("%+v", i)
	}
	if same, e := x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok"); e != nil || same.State != "approved" {
		t.Fatal(same, e)
	}
	_, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "rejected", "ok")
	wantErr(t, e, store.ErrConflict)

	// Nothing is sent before its time, and nobody thinks that it is stuck.
	run := testdb.Executions(t)
	if out, e := run.Begin(ctx, x.ID, items[0].PayoutID, time.Minute); e != nil || out.Wait < 59*time.Minute || out.Wait > time.Hour+time.Second || out.Attempts != 0 {
		t.Fatalf("%+v %v", out, e)
	}
	x.wantState(items[0].PayoutID, "approved")
	stalled, e := run.Stalled(ctx, 0, 100_000)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range stalled {
		if s.IntentID == items[0].PayoutID {
			t.Fatal("a payout that waits for its time is not stalled")
		}
	}
	other := testdb.NewTenant(t, x.migrator)
	_, e = x.f.Batch(ctx, other.As("owner"), b.ID)
	wantErr(t, e, store.ErrNotFound)
	_, e = x.f.CancelBatch(ctx, other.As("owner"), b.ID, "x")
	wantErr(t, e, store.ErrNotFound)

	// What the database itself refuses.
	for _, q := range []string{"update cufs.payout_batches set state='finished' where id=$1", "update cufs.payout_batches set state='approval_pending' where id=$1", "update cufs.payout_batch_items set intent_id=gen_random_uuid() where batch_id=$1",
		"insert into cufs.payout_batch_items(tenant_id,mode,batch_id,item,recipient_id,amount_minor) select tenant_id,mode,batch_id,3,recipient_id,1 from cufs.payout_batch_items where batch_id=$1 and item=1"} {
		if e := x.exec(x.api, q, b.ID); testdb.Code(e) != raised {
			t.Errorf("%s: %v", q, e)
		}
	}
	for _, q := range []string{"update cufs.payout_batches set send_at=null where id=$1", "update cufs.payout_batch_items set amount_minor=1 where batch_id=$1", "delete from cufs.payout_batch_items where batch_id=$1",
		"insert into cufs.executions(tenant_id,mode,intent_id,next_try_at) select tenant_id,mode,intent_id,now() from cufs.payout_batch_items where batch_id=$1"} {
		if e := x.exec(x.migrator, q, b.ID); testdb.Code(e) != raised {
			t.Errorf("%s: %v", q, e)
		}
	}
	wantCode(t, x.exec(x.api, "update cufs.payout_batches set amount_minor=1 where id=$1", b.ID), denied)
	wantCode(t, x.exec(x.api, "select * from cufs.finish_batch($1,$2)", x.ID, items[0].PayoutID), denied)
	wantCode(t, x.exec(run.Pool, "select * from cufs.cancel_batch($1,$2,'x','y')", x.ID, b.ID), denied)
	wantCode(t, x.exec(run.Pool, "select 1 from cufs.payout_batches"), denied)
	wantCode(t, x.exec(x.api, "select * from cufs.cancel_batch($1,$2,'x','y')", other.ID, b.ID), raised)
}

func TestOneFailedPayoutDoesNotStopABatch(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	b := x.approvedBatch(nil, pays(x.recipientID(), 1000, 2000, 3000)...)
	run, items := testdb.Executions(t), itemsOf(t, b)
	for n, says := range []provider.Outcome{provider.Succeeded, provider.Failed, provider.Succeeded} {
		id := items[n].PayoutID
		if _, e := run.Begin(ctx, x.ID, id, time.Minute); e != nil {
			t.Fatal(e)
		}
		if e := run.Finish(ctx, x.ID, id, answered(says)); e != nil {
			t.Fatal(e)
		}
		if part, last := x.ended(run, id); !part || last != (n == 2) {
			t.Fatal(n, part, last)
		}
	}
	if part, last := x.ended(run, items[2].PayoutID); !part || last {
		t.Fatal("a batch finishes once")
	}
	b, e := x.f.Batch(ctx, x.As("auditor"), b.ID)
	if e != nil || b.State != "finished" || b.Succeeded != 2 || b.SucceededMinor != 4000 || b.Failed != 1 || itemsOf(t, b)[1].Failure == "" {
		t.Fatalf("%+v %v", b, e)
	}
	x.wantMoney("6000", "6000", "0")
	_, e = x.f.CancelBatch(ctx, x.As("owner"), b.ID, "Late")
	wantErr(t, e, store.ErrConflict)
	if part, _ := x.ended(run, x.paid().ID); part {
		t.Fatal("this payment is in no batch")
	}
	for state, want := range map[string]int{"": 1, "finished": 1, "approved": 0} {
		if list, total, e := x.f.Batches(ctx, x.As("auditor"), state, 10, 0); e != nil || total != want || len(list) != want {
			t.Errorf("%q: %d %v", state, total, e)
		}
	}
}

func TestCancellingABatch(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	who, run := x.recipientID(), testdb.Executions(t)
	// Before anybody approved it.
	b, e := x.batch(in(time.Hour), pays(who, 1000)...)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.f.CancelBatch(ctx, x.As("auditor"), b.ID, "Wrong week")
	wantErr(t, e, store.ErrForbidden)
	for range 2 { // the same again gives the same answer
		if b, e = x.f.CancelBatch(ctx, x.As("maker"), b.ID, "Wrong week"); e != nil || b.State != "cancelled" || *b.CancelReason != "Wrong week" {
			t.Fatalf("%+v %v", b, e)
		}
	}
	_, e = x.f.CancelBatch(ctx, x.As("maker"), b.ID, "Other")
	wantErr(t, e, store.ErrConflict)
	_, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok")
	wantErr(t, e, store.ErrConflict)

	// Approved, before its time: every payout is stopped and its money is free.
	b = x.approvedBatch(in(time.Hour), pays(who, 1000, 2000)...)
	x.wantMoney("10000", "7000", "3000")
	if b, e = x.f.CancelBatch(ctx, x.As("checker"), b.ID, "Wrong week"); e != nil || b.Failed != 2 {
		t.Fatalf("%+v %v", b, e)
	}
	for _, i := range itemsOf(t, b) {
		if i.State != "failed" || i.Failure != "Cancelled before it was sent" {
			t.Fatalf("%+v", i)
		}
		_, e = run.Begin(ctx, x.ID, i.PayoutID, time.Minute)
		wantErr(t, e, store.ErrNotFound)
		if _, last := x.ended(run, i.PayoutID); last {
			t.Fatal("a cancelled batch does not finish")
		}
	}
	x.wantMoney("10000", "10000", "0")

	// One is on its way already: it goes on, the other is stopped.
	b = x.approvedBatch(nil, pays(who, 1000, 2000)...)
	items := itemsOf(t, b)
	if _, e = run.Begin(ctx, x.ID, items[0].PayoutID, time.Minute); e != nil {
		t.Fatal(e)
	}
	if b, e = x.f.CancelBatch(ctx, x.As("owner"), b.ID, "Stop"); e != nil || b.Failed != 1 {
		t.Fatalf("%+v %v", b, e)
	}
	if e = run.Finish(ctx, x.ID, items[0].PayoutID, answered(provider.Succeeded)); e != nil {
		t.Fatal(e)
	}
	x.ended(run, items[0].PayoutID)
	if b, e = x.f.Batch(ctx, x.As("owner"), b.ID); e != nil || b.State != "cancelled" || b.Succeeded != 1 || b.Failed != 1 {
		t.Fatalf("%+v %v", b, e)
	}
	x.wantMoney("9000", "9000", "0")

	// Everything is on its way: too late.
	b = x.approvedBatch(nil, pays(who, 1000)...)
	if _, e = run.Begin(ctx, x.ID, itemsOf(t, b)[0].PayoutID, time.Minute); e != nil {
		t.Fatal(e)
	}
	_, e = x.f.CancelBatch(ctx, x.As("owner"), b.ID, "Stop")
	wantErr(t, e, store.ErrConflict)
	if b, e = x.f.Batch(ctx, x.As("owner"), b.ID); e != nil || b.State != "approved" {
		t.Fatal(b.State, e)
	}
}

// Sending and cancelling at the same moment: every payout is either sent or stopped, never both, never neither.
func TestCancellingWhileSending(t *testing.T) {
	x := setup(t)
	x.fund(100_000)
	who, run := x.recipientID(), testdb.Executions(t)
	for range 8 {
		b := x.approvedBatch(nil, pays(who, 100, 100, 100, 100, 100, 100)...)
		items := itemsOf(t, b)
		sent := make(chan int, len(items))
		for _, i := range items {
			go func() {
				out, e := run.Begin(ctx, x.ID, i.PayoutID, time.Minute)
				switch {
				case e == nil && out.Attempts == 1:
					sent <- 1
				case errors.Is(e, store.ErrNotFound):
					sent <- 0
				default:
					t.Error(out, e)
					sent <- 0
				}
			}()
		}
		b, cancelled := x.f.CancelBatch(ctx, x.As("owner"), b.ID, "Stop")
		n := 0
		for range items {
			n += <-sent
		}
		if cancelled != nil && !errors.Is(cancelled, store.ErrConflict) {
			t.Fatal(cancelled)
		}
		if cancelled == nil && n+b.Failed != len(items) || cancelled != nil && n != len(items) {
			t.Fatalf("%d sent, %d stopped, %v", n, b.Failed, cancelled)
		}
	}
}

func TestABatchIsDecidedOnce(t *testing.T) {
	x := setup(t)
	x.fund(1000)
	who := x.recipientID()
	first, e := x.batch(nil, pays(who, 600)...)
	if e != nil {
		t.Fatal(e)
	}
	second, e := x.batch(nil, pays(who, 100, 500)...)
	if e != nil {
		t.Fatal(e)
	}
	results := make(chan error, parallel)
	for range parallel {
		go func() {
			_, e := x.f.DecideBatch(ctx, x.As("checker"), first.ID, "approved", "ok")
			results <- e
		}()
	}
	for range parallel {
		if e := <-results; e != nil {
			t.Error(e)
		}
	}
	x.wantMoney("1000", "400", "600")
	// The money went to the first one. Nothing of the second one is held.
	_, e = x.f.DecideBatch(ctx, x.As("checker"), second.ID, "approved", "ok")
	var item store.ItemError
	if !errors.As(e, &item) || item.Item != 2 || !errors.Is(e, store.ErrNotEnoughFunds) {
		t.Fatal(e)
	}
	x.wantMoney("1000", "400", "600")
	if b, e := x.f.DecideBatch(ctx, x.As("checker"), second.ID, "rejected", "No"); e != nil || b.State != "rejected" || *b.DecisionReason != "No" {
		t.Fatalf("%+v %v", b, e)
	}
}

// Limits count every payout of a batch, before and at the approval.
func TestABatchCannotPassALimit(t *testing.T) {
	x := setup(t)
	x.fund(100_000)
	x.limited("shop", "transfer", 0, 5000, 0)
	who := x.recipientID()
	_, e := x.batch(nil, pays(who, 3000, 2000, 1)...)
	var item store.ItemError
	if !errors.As(e, &item) || item.Item != 3 {
		t.Fatal(e)
	}
	b, e := x.batch(nil, pays(who, 3000, 2000)...)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = x.transfer(1); e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok"); !errors.As(e, &item) || item.Item != 2 {
		t.Fatal(e)
	}
}

// The largest batch must fit well within the time that one request of the API may take.
func TestTheLargestBatch(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	who := x.recipientID()
	var all []financial.BatchPayout
	for range financial.MaxBatch {
		all = append(all, pays(who, 100)...)
	}
	start := time.Now()
	b, e := x.batch(nil, all...)
	if e != nil {
		t.Fatal(e)
	}
	made := time.Since(start)
	start = time.Now()
	if b, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	approved := time.Since(start)
	start = time.Now()
	if b, e = x.f.CancelBatch(ctx, x.As("checker"), b.ID, "Stop"); e != nil || b.Failed != financial.MaxBatch {
		t.Fatal(b.Failed, e)
	}
	t.Logf("made %v, approved %v, cancelled %v", made, approved, time.Since(start))
}
