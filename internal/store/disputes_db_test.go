package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func (x fixture) dispute(payment string, amount int64) (store.Dispute, error) {
	return x.f.OpenDispute(ctx, x.As("sandbox_operator"), store.NewDispute{PaymentID: payment, Amount: amount, Reason: "not_received"})
}
func (x fixture) disputed(amount int64) store.Dispute {
	x.t.Helper()
	d, e := x.dispute(x.fund(amount), amount)
	if e != nil {
		x.t.Fatal(e)
	}
	return d
}
func (x fixture) outcome(id, outcome string) (store.Dispute, error) {
	return x.f.DecideDispute(ctx, x.As("sandbox_operator"), id, outcome)
}

var receipt = store.DisputeFile{Kind: "order", Name: "Receipt.pdf", Type: "application/pdf", Content: []byte("%PDF-1.7 test")}

func TestDisputeFromOpenedToWon(t *testing.T) {
	x := setup(t)
	pay := x.fund(1000)
	d, e := x.dispute(pay, 600)
	if e != nil || d.State != "evidence_required" || d.Amount != "600" || d.PaymentID != pay || string(d.Files) != "[]" || d.Accepted {
		t.Fatalf("%+v %v", d, e)
	}
	x.wantMoney("1000", "400", "600")
	_, e = x.transfer(401)
	wantErr(t, e, store.ErrNotEnoughFunds)
	_, e = x.refund(pay, 401)
	wantErr(t, e, store.ErrRefundExceedsPayment)
	_, e = x.dispute(pay, 100)
	wantErr(t, e, store.ErrAlreadyDisputed)
	if i, e := x.f.Get(ctx, x.As("owner"), pay); e != nil || i.DisputeID != d.ID || i.DisputeState != "evidence_required" || i.DisputedMinor != 600 {
		t.Fatalf("%+v %v", i, e)
	}

	maker := x.As("maker")
	_, e = x.f.SubmitDispute(ctx, maker, d.ID)
	wantErr(t, e, store.ErrNoEvidence)
	if d, e = x.f.AddEvidence(ctx, maker, d.ID, receipt); e != nil || !strings.Contains(string(d.Files), `"name": "Receipt.pdf"`) || !strings.Contains(string(d.Files), `"size": 13`) {
		t.Fatalf("%s %v", d.Files, e)
	}
	newer := receipt
	newer.Name, newer.Content = "Better.pdf", []byte("%PDF-1.7 better")
	if d, e = x.f.AddEvidence(ctx, maker, d.ID, newer); e != nil || strings.Contains(string(d.Files), "Receipt") {
		t.Fatalf("%s %v", d.Files, e)
	}
	if got, e := x.f.Evidence(ctx, x.As("auditor"), d.ID, "order"); e != nil || got.Name != newer.Name || got.Type != newer.Type || string(got.Content) != string(newer.Content) {
		t.Fatalf("%+v %v", got, e)
	}
	_, e = x.f.Evidence(ctx, maker, d.ID, "delivery")
	wantErr(t, e, store.ErrNotFound)
	if d, e = x.f.WriteStatement(ctx, maker, d.ID, "It was delivered."); e != nil || d.Statement != "It was delivered." {
		t.Fatalf("%+v %v", d, e)
	}
	_, e = x.outcome(d.ID, "won") // nothing to judge yet
	wantErr(t, e, store.ErrDisputeMoved)
	if d, e = x.f.SubmitDispute(ctx, maker, d.ID); e != nil || d.State != "submitted" || d.SubmittedAt == nil {
		t.Fatalf("%+v %v", d, e)
	}
	_, e = x.f.AddEvidence(ctx, maker, d.ID, receipt)
	wantErr(t, e, store.ErrDisputeMoved)
	_, e = x.f.AcceptDispute(ctx, x.As("owner"), d.ID)
	wantErr(t, e, store.ErrDisputeMoved)
	if d, e = x.outcome(d.ID, "under_review"); e != nil || d.ClosedAt != nil {
		t.Fatalf("%+v %v", d, e)
	}
	x.wantMoney("1000", "400", "600")
	if d, e = x.outcome(d.ID, "won"); e != nil || d.State != "won" || d.ClosedAt == nil {
		t.Fatalf("%+v %v", d, e)
	}
	x.wantMoney("1000", "1000", "0")
	_, e = x.outcome(d.ID, "lost")
	wantErr(t, e, store.ErrDisputeMoved)
	if _, e = x.refund(pay, 1000); e != nil {
		t.Fatal("a won dispute sets the payment free", e)
	}
}

func TestALostDisputeTakesTheMoneyOnce(t *testing.T) {
	x := setup(t)
	first, second, third := x.disputed(1000), x.disputed(500), x.disputed(300)
	x.wantMoney("1800", "0", "1800")
	for _, e := range race(func(i int) error {
		if i%2 == 0 {
			_, e := x.outcome(first.ID, "lost")
			return e
		}
		_, e := x.f.AcceptDispute(ctx, x.As("checker"), first.ID)
		return e
	}) {
		if e != nil && !errors.Is(e, store.ErrDisputeMoved) {
			t.Error(e)
		}
	}
	x.wantMoney("800", "0", "800")
	_, e := x.refund(first.PaymentID, 1)
	wantErr(t, e, store.ErrRefundExceedsPayment)
	if d, e := x.f.AcceptDispute(ctx, x.As("checker"), second.ID); e != nil || d.State != "lost" || !d.Accepted {
		t.Fatalf("%+v %v", d, e)
	}
	if d, e := x.outcome(third.ID, "withdrawn"); e != nil || d.State != "withdrawn" {
		t.Fatalf("%+v %v", d, e)
	}
	x.wantMoney("300", "300", "0")
}

func TestSettlementsKeepDisputedMoney(t *testing.T) {
	x := setup(t)
	owner := x.As("owner")
	x.bank("4821")
	d := x.disputed(400)
	x.fund(1000)
	list, _ := x.settlements(store.SettlementFilter{})
	if len(list) != 1 || list[0].Gross != "1400" || list[0].Disputes != "400" || list[0].Amount != "1000" {
		t.Fatalf("%+v", list)
	}
	paid, e := x.f.PaySettlement(ctx, owner, "1000")
	if e != nil || paid.Disputes != "400" {
		t.Fatalf("%+v %v", paid, e)
	}
	if _, e = x.outcome(d.ID, "lost"); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("0", "0", "0")

	// Disputed after it was paid out: the next settlement makes up for it.
	old := x.fund(700)
	if _, e = x.f.PaySettlement(ctx, owner, "700"); e != nil {
		t.Fatal(e)
	}
	if d, e = x.dispute(old, 700); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("0", "-700", "700")
	if _, e = x.outcome(d.ID, "lost"); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("-700", "-700", "0")
	x.fund(900)
	if paid, e = x.f.PaySettlement(ctx, owner, "200"); e != nil || paid.Earlier != "-700" || paid.Gross != "900" {
		t.Fatalf("%+v %v", paid, e)
	}
	x.wantMoney("0", "0", "0")

	// Money that only becomes available later stays apart from a loss of today.
	pay := x.confirmed() // 2462 after the fee
	x.fund(500)
	if d, e = x.dispute(pay.ID, 100); e != nil {
		t.Fatal(e)
	}
	if _, e = x.outcome(d.ID, "lost"); e != nil {
		t.Fatal(e)
	}
	if b, e := x.f.Balance(ctx, owner); e != nil || b.Pending != "2462" || b.Available != "400" {
		t.Fatalf("%+v %v", b, e)
	}
}

func TestDisputeDeadline(t *testing.T) {
	x := setup(t)
	maker, d := x.As("maker"), x.disputed(100)
	last, _ := time.Parse(time.DateOnly, d.RespondBy)
	x.f.Now = func() time.Time { return last.Add(22*time.Hour + 59*time.Minute) } // a minute before midnight in Lagos
	if _, e := x.f.WriteStatement(ctx, maker, d.ID, "In time"); e != nil {
		t.Fatal(e)
	}
	x.f.Now = func() time.Time { return last.Add(23 * time.Hour) }
	_, e := x.f.WriteStatement(ctx, maker, d.ID, "Late")
	wantErr(t, e, store.ErrDeadlinePassed)
	_, e = x.f.AddEvidence(ctx, maker, d.ID, receipt)
	wantErr(t, e, store.ErrDeadlinePassed)
	_, e = x.f.SubmitDispute(ctx, maker, d.ID)
	wantErr(t, e, store.ErrDeadlinePassed)
	if _, e = x.f.AcceptDispute(ctx, x.As("owner"), d.ID); e != nil {
		t.Fatal(e)
	}
}

func TestDisputeLimitsAndLists(t *testing.T) {
	x := setup(t)
	pay := x.fund(1000)
	if _, e := x.refund(pay, 700); e != nil {
		t.Fatal(e)
	}
	_, e := x.dispute(pay, 301)
	wantErr(t, e, store.ErrDisputeTooLarge)
	_, e = x.dispute(x.create("payment").ID, 1)
	wantErr(t, e, store.ErrNotDisputable)
	_, e = x.dispute("00000000-0000-4000-8000-000000000000", 1)
	wantErr(t, e, store.ErrPaymentNotFound)
	d, e := x.dispute(pay, 300)
	if e != nil {
		t.Fatal(e)
	}
	closed := x.disputed(50)
	if _, e = x.outcome(closed.ID, "withdrawn"); e != nil {
		t.Fatal(e)
	}
	for _, v := range []struct {
		filter store.DisputeFilter
		want   string
	}{
		{store.DisputeFilter{}, d.ID + closed.ID}, {store.DisputeFilter{State: "withdrawn"}, closed.ID}, {store.DisputeFilter{State: "won"}, ""},
		{store.DisputeFilter{Query: "DSP-" + strings.ToUpper(d.ID[:8])}, d.ID}, {store.DisputeFilter{Query: "pay-" + closed.PaymentID[:8]}, closed.ID},
		{store.DisputeFilter{Query: strings.ToLower(closed.Reference)}, closed.ID}, {store.DisputeFilter{Query: "%"}, ""}, {store.DisputeFilter{Query: "dsp-"}, ""},
		{store.DisputeFilter{From: d.RespondBy, To: d.RespondBy}, d.ID + closed.ID}, {store.DisputeFilter{To: "2020-01-01"}, ""},
	} {
		v.filter.Limit = 10
		out, total, e := x.f.Disputes(ctx, x.As("auditor"), v.filter)
		got := ""
		for _, one := range out {
			got += one.ID
		}
		if e != nil || got != v.want || total != len(out) {
			t.Errorf("%+v: %+v %v", v.filter, out, e)
		}
	}
	if out, total, e := x.f.Disputes(ctx, x.As("auditor"), store.DisputeFilter{Limit: 1, Offset: 1}); e != nil || total != 2 || out[0].ID != closed.ID {
		t.Fatal(out, total, e)
	}
	other := fixture{t, x.api, x.migrator, x.f, testdb.NewTenant(t, x.migrator)}
	if out, total, e := x.f.Disputes(ctx, other.As("owner"), store.DisputeFilter{Limit: 10}); e != nil || total != 0 || len(out) != 0 {
		t.Fatal(out, e)
	}
	if _, e = x.f.AddEvidence(ctx, x.As("maker"), d.ID, receipt); e != nil {
		t.Fatal(e)
	}
	_, e = x.f.Dispute(ctx, other.As("owner"), d.ID)
	wantErr(t, e, store.ErrNotFound)
	_, e = x.f.Evidence(ctx, other.As("owner"), d.ID, "order")
	wantErr(t, e, store.ErrNotFound)
	_, e = other.f.AcceptDispute(ctx, other.As("owner"), d.ID)
	wantErr(t, e, store.ErrNotFound)
	_, e = x.dispute(pay, 0)
	if e == nil {
		t.Fatal("an empty dispute was opened")
	}
}

func TestAPaymentIsNotGivenBackTwice(t *testing.T) {
	x := setup(t)
	pay, won := x.fund(1000), 0
	for _, e := range race(func(i int) error {
		if i%2 == 0 {
			_, e := x.dispute(pay, 1000)
			return e
		}
		_, e := x.refund(pay, 1000)
		return e
	}) {
		if e == nil {
			won++
		} else if !errors.Is(e, store.ErrDisputeTooLarge) && !errors.Is(e, store.ErrAlreadyDisputed) && !errors.Is(e, store.ErrRefundExceedsPayment) {
			t.Error(e)
		}
	}
	if won != 1 {
		t.Fatal(won)
	}
}

func TestTheDatabaseProtectsDisputes(t *testing.T) {
	x := setup(t)
	d, pay := x.disputed(1000), x.fund(500)
	if _, e := x.f.AddEvidence(ctx, x.As("maker"), d.ID, receipt); e != nil {
		t.Fatal(e)
	}
	insert := `insert into cufs.disputes(tenant_id,mode,payment_id,amount_minor,reason,respond_by,opened_by) values($1,'sandbox',$2,$3,'duplicate','2030-01-01','x')`
	wantCode(t, x.exec(x.api, insert, x.ID, pay, 501), raised)
	wantCode(t, x.exec(x.api, insert, x.ID, x.create("payment").ID, 1), raised)
	wantCode(t, x.exec(x.api, insert, x.ID, d.PaymentID, 1), "23505")
	wantCode(t, x.exec(x.api, "insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,payment_id) values($1,'sandbox','refund',1,'NGN','R','approval_pending','x',$2)", x.ID, d.PaymentID), raised)
	wantCode(t, x.exec(x.api, "update cufs.disputes set state='lost',closed_at=now()"), raised) // not in the ledger
	wantCode(t, x.exec(x.api, "update cufs.disputes set state='won',closed_at=now(),submitted_by='x',submitted_at=now()"), raised)
	wantCode(t, x.exec(x.api, "update cufs.disputes set state='submitted'"), "23514") // by whom?
	wantCode(t, x.exec(x.api, "update cufs.disputes set amount_minor=1"), denied)
	wantCode(t, x.exec(x.migrator, "update cufs.disputes set amount_minor=1"), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.disputes"), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.dispute_files"), raised)
	// Money can only leave for a dispute that was lost.
	wantCode(t, x.exec(x.api, `insert into cufs.journal(tenant_id,mode,dispute_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
   select $1,'sandbox',$2,d.id,c.id,1000,'NGN','sandbox_simulation','dispute' from cufs.ledger_accounts d cross join cufs.ledger_accounts c where d.code='SIM_MERCHANT_PAYABLE' and c.code='SIM_CLEARING'`, x.ID, d.ID), raised)
	if _, e := x.f.SubmitDispute(ctx, x.As("maker"), d.ID); e != nil {
		t.Fatal(e)
	}
	wantCode(t, x.exec(x.api, "update cufs.dispute_files set name='New.pdf'"), raised)
	wantCode(t, x.exec(x.api, "update cufs.disputes set statement='New',state='under_review'"), raised)
}
