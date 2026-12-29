package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// paid is a confirmed payment of ₦10,000.00: ₦150.00 is the fee, so the shop has ₦9,850.00.
func (x fixture) paid() financial.Intent {
	x.t.Helper()
	in := intent("payment")
	in.AmountMinor = 1_000_000
	made, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	if e == nil {
		made, e = x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), made.ID)
	}
	if e != nil {
		x.t.Fatal(e)
	}
	return made
}

// later moves the clock to a day on which today's payments are available.
func (x fixture) later() fixture {
	x.f.Now = func() time.Time { return time.Now().AddDate(0, 0, 10) }
	return x
}
func (x fixture) wantState(id, want string) financial.Intent {
	x.t.Helper()
	i, e := x.f.Get(ctx, x.As("owner"), id)
	if e != nil || i.State != want {
		x.t.Fatalf("state %s, want %s: %v", i.State, want, e)
	}
	return i
}

// booked gives the shop's ledger entries of one kind, as debit>credit amount.
func (x fixture) booked(id string) (out []string) {
	x.t.Helper()
	e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select j.entry||' '||d.code||'>'||c.code||' '||j.amount_minor from cufs.journal j join cufs.ledger_accounts d on d.id=j.debit_account
   join cufs.ledger_accounts c on c.id=j.credit_account where j.intent_id=$1`, id)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, pgx.RowTo[string])
		return e
	})
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}

func answered(o provider.Outcome) provider.Evidence {
	e := provider.Evidence{Provider: "test", Reference: "ref-1", Outcome: o}
	if o == provider.Failed {
		e.Reason = "Account closed"
	}
	return e
}

// The example of the audit of December 2026: before executions, ₦4,000.00 stayed held and owed for ever.
func TestARefundLeavesTheBooks(t *testing.T) {
	x := setup(t).later()
	x.bank("4821")
	pay := x.paid()
	x.wantMoney("985000", "985000", "0")
	refund, e := x.refund(pay.ID, 400_000)
	if e != nil {
		t.Fatal(e)
	}
	x.wantMoney("985000", "585000", "400000")
	x.decide(refund.ID, "approved")
	x.wantMoney("985000", "585000", "400000") // approved is only permission
	if got := x.booked(refund.ID); len(got) != 0 {
		t.Fatal(got)
	}
	testdb.Execute(t, x.ID, refund.ID)
	x.wantMoney("585000", "585000", "0")
	x.wantState(refund.ID, "succeeded")
	if got := x.booked(refund.ID); len(got) != 1 || got[0] != "refund SIM_MERCHANT_PAYABLE>SIM_CLEARING 400000" {
		t.Fatal(got)
	}
	if p := x.wantState(pay.ID, "sandbox_confirmed"); p.RefundedMinor != 400_000 || p.RefundPendingMinor != 0 {
		t.Fatalf("%+v", p)
	}
	done, e := x.f.PaySettlement(ctx, x.As("owner"), "585000")
	if e != nil || done.Refunds != "400000" || done.Earlier != "0" {
		t.Fatalf("%+v %v", done, e)
	}
	x.wantMoney("0", "0", "0")
}

func TestATransferLeavesTheBooks(t *testing.T) {
	x := setup(t).later()
	x.bank("4821")
	x.paid()
	id, e := x.transfer(300_000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(id, "approved")
	testdb.Execute(t, x.ID, id)
	x.wantMoney("685000", "685000", "0")
	if got := x.booked(id); len(got) != 1 || got[0] != "transfer SIM_MERCHANT_PAYABLE>SIM_CLEARING 300000" {
		t.Fatal(got)
	}
	done, e := x.f.PaySettlement(ctx, x.As("owner"), "685000")
	if e != nil || done.Transfers != "300000" || done.Earlier != "0" {
		t.Fatalf("%+v %v", done, e)
	}
	x.wantMoney("0", "0", "0")
}

// What a settlement kept back for a refund leaves the books when the refund is carried out, not with a later settlement.
func TestARefundCarriedOutAfterItsSettlement(t *testing.T) {
	x := setup(t).later()
	x.bank("4821")
	pay := x.paid()
	refund, e := x.refund(pay.ID, 400_000)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.PaySettlement(ctx, x.As("owner"), "585000"); e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	testdb.Execute(t, x.ID, refund.ID)
	x.wantMoney("0", "0", "0")
	x.fund(1000)
	next, e := x.f.PaySettlement(ctx, x.As("owner"), "1000")
	if e != nil || next.Refunds != "400000" || next.Earlier != "400000" {
		t.Fatalf("%+v %v", next, e)
	}
	x.wantMoney("0", "0", "0")
}

func TestAFailedExecutionGivesTheMoneyBack(t *testing.T) {
	x := setup(t).later()
	pay := x.paid()
	run := testdb.Executions(t)
	refund, e := x.refund(pay.ID, 1_000_000)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.refund(pay.ID, 1)
	wantErr(t, e, store.ErrRefundExceedsPayment)
	x.decide(refund.ID, "approved")
	if _, e = run.Begin(ctx, x.ID, refund.ID, time.Minute); e != nil {
		t.Fatal(e)
	}
	if p := x.wantState(pay.ID, "sandbox_confirmed"); p.RefundPendingMinor != 1_000_000 || p.RefundedMinor != 0 {
		t.Fatalf("%+v", p)
	}
	x.wantState(refund.ID, "processing")
	x.wantMoney("985000", "-15000", "1000000")
	if e = run.Finish(ctx, x.ID, refund.ID, answered(provider.Failed)); e != nil {
		t.Fatal(e)
	}
	if i := x.wantState(refund.ID, "failed"); i.FailureReason != "Account closed" {
		t.Fatalf("%+v", i)
	}
	x.wantMoney("985000", "985000", "0")
	if got := x.booked(refund.ID); len(got) != 0 {
		t.Fatal(got)
	}
	if _, e = x.refund(pay.ID, 1_000_000); e != nil {
		t.Fatal("the payment can be refunded again", e)
	}
}

// A shop received ₦9,850.00 of a payment of ₦10,000.00, and can still give back all of it; but nothing beyond the fees.
func TestRefundsNeedMoney(t *testing.T) {
	x := setup(t)
	first, second := x.paid(), x.paid()
	for _, p := range []financial.Intent{first, second} { // on the same day, before the money is available
		if _, e := x.refund(p.ID, 1_000_000); e != nil {
			t.Fatal(e)
		}
	}
	x.wantMoney("1970000", "-30000", "2000000")

	// The case of the audit: everything was sent out, and then a full refund was still accepted.
	y := setup(t).later()
	pay := y.paid()
	id, e := y.transfer(985_000)
	if e != nil {
		t.Fatal(e)
	}
	_, e = y.refund(pay.ID, 1_000_000)
	wantErr(t, e, store.ErrNotEnoughFunds)
	y.decide(id, "approved")
	testdb.Execute(t, y.ID, id)
	_, e = y.refund(pay.ID, 1_000_000)
	wantErr(t, e, store.ErrNotEnoughFunds)
	y.wantMoney("0", "0", "0")
	y.fund(985_000) // other money can pay for it
	if _, e = y.refund(pay.ID, 1_000_000); e != nil {
		t.Fatal(e)
	}
}

// A refund of today's payment uses the money that is still on its way, so older money stays free to send or settle.
func TestARefundUsesItsOwnPaymentFirst(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	x.fund(5000)
	pay := x.paid()
	refund, e := x.refund(pay.ID, 1_000_000)
	if e != nil {
		t.Fatal(e)
	}
	x.wantMoney("990000", "-10000", "1000000")
	_, e = x.f.PaySettlement(ctx, x.As("owner"), "5000") // 5,000 less 15,000 of fee
	wantErr(t, e, store.ErrNothingToSettle)
	x.fund(20_000)
	x.wantMoney("1010000", "10000", "1000000")
	x.decide(refund.ID, "approved")
	testdb.Execute(t, x.ID, refund.ID)
	x.wantMoney("10000", "10000", "0")
	if _, e = x.f.PaySettlement(ctx, x.As("owner"), "10000"); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("0", "0", "0")
}

// Refunds and transfers asked for at the same moment never take the same money twice.
func TestRefundsAndTransfersTakeTurns(t *testing.T) {
	x := setup(t).later()
	pay := x.paid()
	won := 0
	for _, e := range race(func(i int) error {
		if i%2 == 0 {
			_, e := x.transfer(985_000)
			return e
		}
		_, e := x.refund(pay.ID, 1_000_000)
		return e
	}) {
		if e == nil {
			won++
		} else if !errors.Is(e, store.ErrNotEnoughFunds) && !errors.Is(e, store.ErrRefundExceedsPayment) {
			t.Fatal(e)
		}
	}
	if won != 1 {
		t.Fatal(won)
	}
}

func TestOnlyOneWorkerTakesAnExecution(t *testing.T) {
	x := setup(t).later()
	run := testdb.Executions(t)
	refund, e := x.refund(x.paid().ID, 1000)
	if e != nil {
		t.Fatal(e)
	}
	_, e = run.Begin(ctx, x.ID, refund.ID, time.Minute)
	wantErr(t, e, store.ErrNotFound) // not approved yet
	x.decide(refund.ID, "approved")
	taken := make([]store.Execution, parallel)
	free := 0
	for i, e := range race(func(i int) (e error) { taken[i], e = run.Begin(ctx, x.ID, refund.ID, time.Minute); return }) {
		if e != nil {
			t.Fatal(e)
		}
		if taken[i].Wait == 0 {
			free++
			if r := taken[i].Request; r.IdempotencyKey != refund.ID || r.Capability != "refund" || r.AmountMinor != 1000 || r.PaymentID != refund.PaymentID || taken[i].Attempts != 1 {
				t.Fatalf("%+v", taken[i])
			}
		}
	}
	if free != 1 {
		t.Fatal(free)
	}
	// The same answer from everybody is written down once.
	for _, e := range race(func(int) error { return run.Finish(ctx, x.ID, refund.ID, answered(provider.Succeeded)) }) {
		if e != nil {
			t.Fatal(e)
		}
	}
	// An answer that comes too late changes nothing.
	if e = run.Finish(ctx, x.ID, refund.ID, answered(provider.Failed)); e != nil {
		t.Fatal(e)
	}
	x.wantState(refund.ID, "succeeded")
	if got := x.booked(refund.ID); len(got) != 1 {
		t.Fatal(got)
	}
	var events int
	if e = store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "select count(*) from cufs.outbox where aggregate_id=$1 and event_type in ('intent.processing','intent.succeeded','intent.failed')", refund.ID).Scan(&events)
	}); e != nil || events != 2 {
		t.Fatal(events, e)
	}
	_, e = run.Begin(ctx, x.ID, refund.ID, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	wantErr(t, run.Finish(ctx, x.ID, refund.ID, answered(provider.Unknown)), store.ErrConflict)
}

func TestStalledExecutionsAreFound(t *testing.T) {
	x := setup(t).later()
	run := testdb.Executions(t)
	pay := x.paid()
	approved, e1 := x.refund(pay.ID, 1000)
	processing, e2 := x.refund(pay.ID, 1000)
	if e1 != nil || e2 != nil {
		t.Fatal(e1, e2)
	}
	x.decide(approved.ID, "approved")
	x.decide(processing.ID, "approved")
	if _, e := run.Begin(ctx, x.ID, processing.ID, -time.Second); e != nil {
		t.Fatal(e)
	}
	find := func(age time.Duration) (n int) {
		all, e := run.Stalled(ctx, age, 100_000)
		if e != nil {
			t.Fatal(e)
		}
		for _, s := range all {
			if s.TenantID == x.ID {
				n++
			}
		}
		return n
	}
	if n := find(0); n != 2 {
		t.Fatal(n)
	}
	if n := find(time.Hour); n != 0 {
		t.Fatal(n)
	}
	// The next try is a second one, so the provider is asked before anything is sent.
	if again, e := run.Begin(ctx, x.ID, processing.ID, time.Minute); e != nil || again.Attempts != 2 || again.Wait != 0 {
		t.Fatalf("%+v %v", again, e)
	}
}

// Whatever the code does, the database lets money leave only with permission, an answer and a matching entry.
func TestTheDatabaseProtectsExecutions(t *testing.T) {
	x := setup(t).later()
	run := testdb.Executions(t)
	pay := x.paid()
	refund, e := x.refund(pay.ID, 1000)
	if e != nil {
		t.Fatal(e)
	}
	const state = "update cufs.intents set state=$2 where id=$1"
	for _, s := range []string{"processing", "succeeded", "failed"} { // not approved
		wantCode(t, x.exec(x.api, state, refund.ID, s), raised)
	}
	x.decide(refund.ID, "approved")
	for _, s := range []string{"processing", "succeeded", "failed", "rejected"} { // no execution
		wantCode(t, x.exec(x.api, state, refund.ID, s), raised)
	}
	insert := "insert into cufs.executions(tenant_id,mode,intent_id,next_try_at) values($1,'sandbox',$2,now())"
	wantCode(t, x.exec(x.api, insert, x.ID, refund.ID), denied)
	book := `insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
 select $1,'sandbox',$2,d.id,c.id,$3,'NGN','sandbox_simulation',$4 from cufs.ledger_accounts d cross join cufs.ledger_accounts c
 where d.tenant_id=$1 and c.tenant_id=$1 and d.code='SIM_MERCHANT_PAYABLE' and c.code='SIM_CLEARING'`
	wantCode(t, x.exec(x.api, book, x.ID, refund.ID, 1000, "refund"), raised) // nothing was carried out
	if _, e = run.Begin(ctx, x.ID, refund.ID, time.Minute); e != nil {
		t.Fatal(e)
	}
	wantCode(t, x.exec(x.api, state, refund.ID, "succeeded"), raised) // no answer, no entry
	if e = run.Finish(ctx, x.ID, refund.ID, answered(provider.Succeeded)); e != nil {
		t.Fatal(e)
	}
	wantCode(t, x.exec(x.api, state, refund.ID, "failed"), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.executions set state='failed' where intent_id=$1", refund.ID), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.executions where intent_id=$1", refund.ID), raised)
	if e = x.exec(x.api, book, x.ID, refund.ID, 1000, "refund"); testdb.Code(e) != "23505" {
		t.Fatal("a second entry", e)
	}
	// The worker has the functions and nothing else, and the API has none of them.
	wantCode(t, x.exec(run.Pool, state, refund.ID, "failed"), denied)
	wantCode(t, x.exec(run.Pool, "select * from cufs.executions"), denied)
	for _, call := range []string{"select * from cufs.begin_execution($1,$2,'1 minute')", "select cufs.finish_execution($1,$2,'succeeded','x','y','')", "select cufs.delay_execution($1,$2,'1 hour')"} {
		wantCode(t, x.exec(x.api, call, x.ID, refund.ID), denied)
	}
	// Another shop's request cannot be reached by naming the wrong shop.
	other := testdb.NewTenant(t, x.migrator)
	_, e = run.Begin(ctx, other.ID, refund.ID, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	wantCode(t, run.Finish(ctx, other.ID, refund.ID, answered(provider.Succeeded)), raised)
}
