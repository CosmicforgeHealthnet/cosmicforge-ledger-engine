package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// starts gives a settlement that is on its way.
func (x fixture) starts(amount string) store.Settlement {
	x.t.Helper()
	out, e := x.f.PaySettlement(ctx, x.As("owner"), amount)
	if e != nil || out.State != "processing" || out.PaidAt != nil || out.StartedAt == nil {
		x.t.Fatalf("%+v %v", out, e)
	}
	return out
}

// answers takes a settlement as the worker does and writes down an answer.
func (x fixture) answers(id string, o provider.Outcome) store.Settlement {
	x.t.Helper()
	run := testdb.Executions(x.t)
	if _, e := run.BeginSettlement(ctx, x.ID, id, 0); e != nil {
		x.t.Fatal(e)
	}
	if e := run.FinishSettlement(ctx, x.ID, id, answered(o)); e != nil {
		x.t.Fatal(e)
	}
	out, e := x.f.Settlement(ctx, x.As("owner"), id)
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}
func (x fixture) events(id string) (out []string) {
	x.t.Helper()
	if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "select event_type from cufs.outbox where aggregate_id=$1 order by event_type", id)
		if e == nil {
			out, e = pgx.CollectRows(rows, pgx.RowTo[string])
		}
		return e
	}); e != nil {
		x.t.Fatal(e)
	}
	return out
}

func TestMoneyIsHeldWhileASettlementIsOnItsWay(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	pay := x.fund(1000)
	s := x.starts("1000")
	x.wantMoney("1000", "0", "1000") // still the shop's, and nobody can use it twice
	_, e := x.transfer(1)
	wantErr(t, e, store.ErrNotEnoughFunds)
	_, e = x.refund(pay, 1)
	wantErr(t, e, store.ErrNotEnoughFunds)
	_, e = x.f.PaySettlement(ctx, x.As("owner"), "1000")
	wantErr(t, e, store.ErrNothingToSettle)
	_, e = x.f.MatchSettlement(ctx, x.As("owner"), s.ID)
	wantErr(t, e, store.ErrConflict) // not paid yet
	if i, _ := x.f.Get(ctx, x.As("owner"), pay); i.Settlement != "" {
		t.Fatal(i.Settlement)
	}
	// New money does not wait for it, and a customer's dispute cannot stop the bank.
	x.fund(700)
	second := x.starts("700")
	if _, e = x.dispute(pay, 400); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("1700", "-400", "2100")
	if got := x.answers(s.ID, provider.Succeeded); got.State != "paid" || got.PaidAt == nil || got.Failure != "" {
		t.Fatalf("%+v", got)
	}
	x.wantMoney("700", "-400", "1100")
	x.answers(second.ID, provider.Succeeded)
	x.wantMoney("0", "-400", "400")
	if i, _ := x.f.Get(ctx, x.As("owner"), pay); i.Settlement != s.Reference {
		t.Fatal(i.Settlement)
	}
}

func TestAFailedSettlementGoesOutAgain(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	first := x.fund(1000)
	failed := x.answers(x.starts("1000").ID, provider.Failed)
	if failed.State != "failed" || failed.Failure != "Account closed" || failed.PaidAt != nil {
		t.Fatalf("%+v", failed)
	}
	x.wantMoney("1000", "1000", "0")
	_, e := x.f.MatchSettlement(ctx, x.As("owner"), failed.ID)
	wantErr(t, e, store.ErrConflict)
	if list, n := x.settlements(store.SettlementFilter{State: "failed"}); n != 1 || list[0].ID != failed.ID {
		t.Fatal(list)
	}
	// Meanwhile some of it is used, and more comes in. The next batch goes to the account of that moment.
	transfer, e := x.transfer(300)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(transfer, "rejected")
	if transfer, e = x.transfer(200); e != nil {
		t.Fatal(e)
	}
	x.fund(500)
	change, e := x.f.RequestDefault(ctx, x.As("maker"), x.bank("7395"))
	if e == nil {
		_, e = x.f.DecideBank(ctx, x.As("checker"), change.ID, "approved", "ok")
	}
	if e != nil {
		t.Fatal(e)
	}
	next := x.starts("1300")
	if next.Gross != "1500" || next.Transfers != "200" || next.Earlier != "0" || next.Payments != 2 || next.Last4 != "7395" {
		t.Fatalf("%+v", next)
	}
	x.answers(next.ID, provider.Succeeded)
	x.wantMoney("200", "0", "200")
	if i, _ := x.f.Get(ctx, x.As("owner"), first); i.Settlement != next.Reference {
		t.Fatal(i.Settlement)
	}
	// The failed one still shows what was in it.
	if items, n, e := x.f.SettlementPayments(ctx, x.As("owner"), failed.ID, 10, 0); e != nil || n != 1 || items[0].ID != first {
		t.Fatal(items, e)
	}
	if got := x.events(failed.ID); len(got) != 2 || got[0] != "settlement.failed" || got[1] != "settlement.processing" {
		t.Fatal(got)
	}
	x.decide(transfer, "approved")
}

func TestOnlyOneWorkerTakesASettlement(t *testing.T) {
	x := setup(t)
	account := x.bank("4821")
	x.fund(1000)
	s, run := x.starts("1000"), testdb.Executions(t)
	find := func(age time.Duration) (n int) {
		all, e := run.StalledSettlements(ctx, age, 100_000)
		if e != nil {
			t.Fatal(e)
		}
		for _, v := range all {
			if v.TenantID == x.ID && v.SettlementID == s.ID {
				n++
			}
		}
		return
	}
	if find(0) != 1 || find(time.Hour) != 0 { // a lost job is found, a fresh one is left alone
		t.Fatal(find(0), find(time.Hour))
	}
	taken, free := make([]store.Execution, parallel), 0
	for i, e := range race(func(i int) (e error) { taken[i], e = run.BeginSettlement(ctx, x.ID, s.ID, time.Minute); return }) {
		if e != nil {
			t.Fatal(e)
		}
		if taken[i].Wait == 0 {
			free++
			if r := taken[i].Request; r.IdempotencyKey != s.ID || r.Capability != provider.Settle || r.AmountMinor != 1000 || r.Currency != "NGN" || r.BankAccountID != account || taken[i].Attempts != 1 {
				t.Fatalf("%+v", taken[i])
			}
		}
	}
	if free != 1 || find(0) != 0 {
		t.Fatal(free)
	}
	wantErr(t, run.FinishSettlement(ctx, x.ID, s.ID, answered(provider.Unknown)), store.ErrConflict)
	if e := run.DelaySettlement(ctx, x.ID, s.ID, 0); e != nil {
		t.Fatal(e)
	}
	if again, e := run.BeginSettlement(ctx, x.ID, s.ID, 0); e != nil || again.Attempts != 2 || again.Wait != 0 {
		t.Fatalf("%+v %v", again, e)
	}
	for _, e := range race(func(int) error { return run.FinishSettlement(ctx, x.ID, s.ID, answered(provider.Succeeded)) }) {
		if e != nil {
			t.Fatal(e)
		}
	}
	if e := run.FinishSettlement(ctx, x.ID, s.ID, answered(provider.Failed)); e != nil { // too late: changes nothing
		t.Fatal(e)
	}
	x.wantMoney("0", "0", "0")
	if got := x.events(s.ID); len(got) != 2 || got[0] != "settlement.paid" {
		t.Fatal(got)
	}
	_, e := run.BeginSettlement(ctx, x.ID, s.ID, 0)
	wantErr(t, e, store.ErrNotFound)
}

// Whatever the code does, a settlement is in the ledger only with an answer, and its payments are free only after a failure.
func TestTheDatabaseProtectsSettlementsOnTheirWay(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	pay := x.fund(1000)
	s, run := x.starts("1000"), testdb.Executions(t)
	book := `insert into cufs.journal(tenant_id,mode,settlement_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
 select $1,'sandbox',$2,d.id,c.id,1000,'NGN','sandbox_simulation','settlement' from cufs.ledger_accounts d cross join cufs.ledger_accounts c
 where d.tenant_id=$1 and c.tenant_id=$1 and d.code='SIM_MERCHANT_PAYABLE' and c.code='SIM_CLEARING'`
	free := "update cufs.settlement_payments set released_at=now() where settlement_id=$1"
	wantCode(t, x.exec(x.api, book, x.ID, s.ID), raised)
	wantCode(t, x.exec(x.migrator, free, s.ID), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.settlements set state='paid',paid_at=now() where id=$1", s.ID), raised) // not in the ledger
	wantCode(t, x.exec(x.migrator, "update cufs.settlements set state='failed',failed_at=now(),provider='x',failure='x' where id=$1", s.ID), raised)
	for _, call := range []string{"select * from cufs.begin_settlement($1,$2,'1 minute')", "select cufs.finish_settlement($1,$2,'succeeded','x','y','')", "select cufs.delay_settlement($1,$2,'1 hour')"} {
		wantCode(t, x.exec(x.api, call, x.ID, s.ID), denied)
	}
	wantCode(t, x.exec(run.Pool, "select * from cufs.settlements"), denied)
	other := testdb.NewTenant(t, x.migrator)
	_, e := run.BeginSettlement(ctx, other.ID, s.ID, 0)
	wantErr(t, e, store.ErrNotFound)
	wantCode(t, run.FinishSettlement(ctx, other.ID, s.ID, answered(provider.Succeeded)), raised)

	x.answers(s.ID, provider.Failed)
	wantCode(t, x.exec(x.api, book, x.ID, s.ID), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.settlement_payments set released_at=null where settlement_id=$1", s.ID), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.settlements set state='processing',failed_at=null,provider=null,failure=null where id=$1", s.ID), raised)
	wantCode(t, x.exec(x.api, "insert into cufs.settlement_payments(tenant_id,mode,payment_id,settlement_id) values($1,'sandbox',$2,$3)", x.ID, pay, s.ID), raised)
}
