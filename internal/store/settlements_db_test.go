package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func (x fixture) fund(amount int64) string { return testdb.Fund(x.t, x.migrator, x.ID, amount) }
func (x fixture) settlements(filter store.SettlementFilter) ([]store.Settlement, int) {
	x.t.Helper()
	if filter.Limit == 0 {
		filter.Limit = 50
	}
	out, total, e := x.f.Settlements(ctx, x.As("auditor"), filter)
	if e != nil {
		x.t.Fatal(e)
	}
	return out, total
}

// pays starts the settlement that is due and lets the worker send it.
func (x fixture) pays(p identity.Principal, amount string) (store.Settlement, error) {
	x.t.Helper()
	out, e := x.f.PaySettlement(ctx, p, amount)
	if e != nil {
		return out, e
	}
	if out.State != "processing" || out.PaidAt != nil || out.StartedAt == nil {
		x.t.Fatalf("%+v", out)
	}
	testdb.Settle(x.t, x.ID, out.ID)
	return x.f.Settlement(ctx, x.As("owner"), out.ID)
}
func (x fixture) transfer(amount int64) (string, error) {
	in := intent("transfer")
	in.AmountMinor = amount
	out, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	return out.ID, e
}
func (x fixture) wantMoney(total, available, held string) {
	x.t.Helper()
	b, e := x.f.Balance(ctx, x.As("owner"))
	if e != nil || b.PayableMinor != total || b.Available != available || b.Held != held {
		x.t.Fatalf("%+v %v", b, e)
	}
}

func TestSettlementFromDraftToReconciled(t *testing.T) {
	x := setup(t)
	operator := x.As("sandbox_operator")
	if list, total := x.settlements(store.SettlementFilter{}); len(list) != 0 || total != 0 {
		t.Fatal(list)
	}
	pay := x.confirmed() // 2500, of which 38 is the fee
	due := pay.SettlesOn
	list, total := x.settlements(store.SettlementFilter{})
	if total != 1 || list[0].State != "draft" || list[0].ID != due || list[0].Due != due || list[0].Amount != "2462" || list[0].Fees != "38" || list[0].Bank != "" || list[0].Payments != 1 {
		t.Fatalf("%+v", list)
	}
	_, e := x.pays(operator, "2462")
	wantErr(t, e, store.ErrNothingToSettle) // not due yet

	// On the day itself.
	day, _ := time.Parse(time.DateOnly, due)
	x.f.Now = func() time.Time { return day.Add(-30 * time.Minute) } // half past midnight in Lagos
	list, _ = x.settlements(store.SettlementFilter{})
	if list[0].State != "ready" {
		t.Fatalf("%+v", list)
	}
	refund, e := x.refund(pay.ID, 1000)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.transfer(1463)
	wantErr(t, e, store.ErrNotEnoughFunds)
	transfer, e := x.transfer(400)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.pays(operator, "1062")
	wantErr(t, e, store.ErrNoBankAccount)
	first := x.bank("4821")
	_, e = x.pays(operator, "2462")
	wantErr(t, e, store.ErrSettlementChanged)
	_, e = x.pays(x.As("maker"), "1062")
	wantErr(t, e, store.ErrForbidden)
	paid, e := x.pays(operator, "1062")
	if e != nil || paid.State != "paid" || paid.Gross != "2500" || paid.Fees != "38" || paid.Refunds != "1000" || paid.Transfers != "400" || paid.Earlier != "0" || paid.Last4 != "4821" || paid.PaidAt == nil || paid.MatchedAt != nil {
		t.Fatalf("%+v %v", paid, e)
	}
	x.wantMoney("1400", "0", "1400") // what is held stays
	_, e = x.pays(operator, "1062")
	wantErr(t, e, store.ErrNothingToSettle)
	if again, _ := x.f.Get(ctx, operator, pay.ID); again.Settlement != paid.Reference || pay.Settlement != "" {
		t.Fatalf("%+v", again)
	}

	// A rejected transfer sets money free. It goes out with the next batch, to the bank account of that moment.
	x.decide(transfer, "rejected")
	x.wantMoney("1400", "400", "1000")
	second := x.bank("7395")
	change, e := x.f.RequestDefault(ctx, x.As("maker"), second)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.DecideBank(ctx, x.As("checker"), change.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	x.fund(5000)
	next, e := x.pays(operator, "5400")
	if e != nil || next.Earlier != "1400" || next.Refunds != "1000" || next.Last4 != "7395" {
		t.Fatalf("%+v %v", next, e)
	}
	if old, e := x.f.Settlement(ctx, operator, paid.ID); e != nil || old.Last4 != "4821" {
		t.Fatal("a paid batch keeps its bank account", first, old, e)
	}
	x.wantMoney("1000", "0", "1000")

	_, e = x.f.MatchSettlement(ctx, x.As("checker"), paid.ID)
	wantErr(t, e, store.ErrForbidden)
	for range 2 { // the second time changes nothing
		if done, e := x.f.MatchSettlement(ctx, operator, paid.ID); e != nil || done.State != "reconciled" || done.MatchedAt == nil {
			t.Fatalf("%+v %v", done, e)
		}
	}
	x.decide(refund.ID, "approved")
	var events int
	if e = store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "select count(*) from cufs.outbox where event_type like 'settlement.%'").Scan(&events)
	}); e != nil || events != 5 { // two started, two paid, one matched
		t.Fatal(events, e)
	}
}

func TestSettlementListAndPayments(t *testing.T) {
	x := setup(t)
	operator := x.As("sandbox_operator")
	x.bank("4821")
	old := x.fund(1000)
	paid, e := x.pays(operator, "1000")
	if e != nil {
		t.Fatal(e)
	}
	ready, draft := x.fund(700), x.confirmed()
	list, total := x.settlements(store.SettlementFilter{})
	if total != 3 || list[0].State != "draft" || list[1].State != "ready" || list[2].ID != paid.ID || list[1].Amount != "700" || list[0].Amount != "2462" {
		t.Fatalf("%+v", list)
	}
	for offset, want := range []string{list[0].ID, list[1].ID, list[2].ID} {
		if one, n := x.settlements(store.SettlementFilter{Limit: 1, Offset: offset}); len(one) != 1 || one[0].ID != want || n != 3 {
			t.Fatalf("%d %+v", offset, one)
		}
	}
	if none, n := x.settlements(store.SettlementFilter{Offset: 3}); len(none) != 0 || n != 3 {
		t.Fatal(none)
	}
	for _, v := range []struct {
		filter store.SettlementFilter
		want   int
	}{
		{store.SettlementFilter{State: "paid"}, 1}, {store.SettlementFilter{State: "ready"}, 1}, {store.SettlementFilter{State: "reconciled"}, 0},
		{store.SettlementFilter{Query: "stl-"}, 3}, {store.SettlementFilter{Query: list[0].Reference}, 1}, {store.SettlementFilter{Query: "%"}, 0},
		{store.SettlementFilter{From: list[0].Due}, 1}, {store.SettlementFilter{To: list[1].Due}, 2},
	} {
		if got, n := x.settlements(v.filter); len(got) != v.want || n != v.want {
			t.Errorf("%+v: %+v", v.filter, got)
		}
	}
	for id, want := range map[string]string{list[0].ID: draft.ID, list[1].ID: ready, paid.ID: old} {
		if items, n, e := x.f.SettlementPayments(ctx, operator, id, 10, 0); e != nil || n != 1 || len(items) != 1 || items[0].ID != want {
			t.Errorf("%s: %+v %v", id, items, e)
		}
	}
	for _, id := range []string{"2020-01-01", "00000000-0000-4000-8000-000000000000"} {
		_, _, e = x.f.SettlementPayments(ctx, operator, id, 10, 0)
		wantErr(t, e, store.ErrNotFound)
	}
	other := fixture{t, x.api, x.migrator, x.f, testdb.NewTenant(t, x.migrator)}
	if got, n := other.settlements(store.SettlementFilter{}); len(got) != 0 || n != 0 {
		t.Fatal(got)
	}
	_, _, e = x.f.SettlementPayments(ctx, other.As("owner"), paid.ID, 10, 0)
	wantErr(t, e, store.ErrNotFound)
	_, e = x.f.MatchSettlement(ctx, other.As("owner"), paid.ID)
	wantErr(t, e, store.ErrNotFound)
	_, _, e = x.f.Settlements(ctx, x.As("unknown"), store.SettlementFilter{Limit: 1})
	wantErr(t, e, store.ErrForbidden)
}

// A dispute can take more than a batch has. Then nothing is paid, and the next batch makes up for it.
func TestAShortfallMovesToTheNextSettlement(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	old := x.fund(1000)
	if _, e := x.pays(x.As("owner"), "1000"); e != nil {
		t.Fatal(e)
	}
	_, e := x.refund(old, 1000) // the shop has nothing left to give it back with
	wantErr(t, e, store.ErrNotEnoughFunds)
	if _, e := x.dispute(old, 1000); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("0", "-1000", "1000")
	x.fund(600)
	x.confirmed()
	list, _ := x.settlements(store.SettlementFilter{})
	if list[1].Amount != "-400" || list[1].Disputes != "1000" || list[0].Earlier != "-400" || list[0].Amount != "2062" {
		t.Fatalf("%+v", list)
	}
	_, e = x.pays(x.As("owner"), "-400")
	wantErr(t, e, store.ErrNothingToSettle)
}

func TestMoneyIsUsedOnce(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	x.fund(1000)
	// Payouts of everything race with transfers of everything.
	won := 0
	for _, e := range race(func(i int) error {
		if i%2 == 0 {
			_, e := x.transfer(1000)
			return e
		}
		_, e := x.f.PaySettlement(ctx, x.As("owner"), "1000")
		return e
	}) {
		if e == nil {
			won++
		} else if !errors.Is(e, store.ErrNotEnoughFunds) && !errors.Is(e, store.ErrNothingToSettle) {
			t.Error(e)
		}
	}
	if b, e := x.f.Balance(ctx, x.As("owner")); won != 1 || e != nil || b.Available != "0" {
		t.Fatal(won, b, e)
	}
}

func TestTheDatabaseProtectsSettlements(t *testing.T) {
	x := setup(t)
	bank, waiting := x.bank("4821"), x.askBank("7395").AccountID
	x.fund(1000)
	paid, e := x.pays(x.As("owner"), "1000")
	if e != nil {
		t.Fatal(e)
	}
	pay, unpaid := x.fund(1000), x.create("payment").ID
	if _, e = x.transfer(300); e != nil {
		t.Fatal(e)
	}
	try := func(account, payment string, gross, amount, booked int64, settled bool) error {
		return store.Scoped(ctx, x.api, x.ID, func(tx pgx.Tx) error {
			var id string
			if e := tx.QueryRow(ctx, `insert into cufs.settlements(tenant_id,mode,reference,due,gross_minor,fees_minor,refunds_minor,transfers_minor,earlier_minor,amount_minor,payments,bank_account_id,paid_by)
    values($1,'sandbox','STL-20260101','2026-01-01',$2,0,0,$2::bigint-$3::bigint,0,$3,1,$4,'x') returning id::text`, x.ID, gross, amount, account).Scan(&id); e != nil {
				return e
			}
			if settled {
				if _, e := tx.Exec(ctx, "insert into cufs.settlement_payments(tenant_id,mode,payment_id,settlement_id) values($1,'sandbox',$2,$3)", x.ID, payment, id); e != nil {
					return e
				}
			}
			if booked > 0 {
				if _, e := tx.Exec(ctx, `insert into cufs.journal(tenant_id,mode,settlement_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
     select $1,'sandbox',$2,d.id,c.id,$3,'NGN','sandbox_simulation','settlement' from cufs.ledger_accounts d cross join cufs.ledger_accounts c where d.code='SIM_MERCHANT_PAYABLE' and c.code='SIM_CLEARING'`, x.ID, id, booked); e != nil {
					return e
				}
			}
			return nil
		})
	}
	for name, e := range map[string]error{
		"money that is held":     try(bank, pay, 1000, 1000, 1000, true),
		"waiting bank account":   try(waiting, pay, 1000, 700, 700, true),
		"wrong gross":            try(bank, pay, 900, 700, 700, true),
		"no payments":            try(bank, pay, 1000, 700, 700, false),
		"unconfirmed payment":    try(bank, unpaid, 2500, 700, 700, true),
		"not in the ledger":      try(bank, pay, 1000, 700, 0, true),
		"wrong amount in ledger": try(bank, pay, 1000, 700, 600, true),
	} {
		if testdb.Code(e) != raised {
			t.Errorf("%s: %v", name, e)
		}
	}
	if e = try(bank, pay, 1000, 700, 700, true); e != nil {
		t.Fatal(e)
	}
	wantCode(t, try(bank, pay, 1000, 700, 700, true), "23505") // paid out already
	wantCode(t, x.exec(x.api, "insert into cufs.settlement_payments(tenant_id,mode,payment_id,settlement_id) values($1,'sandbox',$2,$3)", x.ID, unpaid, paid.ID), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.settlements set amount_minor=1,gross_minor=1"), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.settlements"), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.settlement_payments"), raised)
	wantCode(t, x.exec(x.api, "update cufs.settlements set amount_minor=1"), denied)
	wantCode(t, x.exec(x.api, "update cufs.settlements set state='reconciled'"), "23514") // by whom?
}
