package store_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func (x fixture) truth(id string) store.Truth {
	x.t.Helper()
	out, e := x.f.Truth(ctx, x.As("auditor"), id)
	if e != nil {
		x.t.Fatal(e)
	}
	if out.FinancialFinality || out.AuthoritativeForLiveMoney || out.ProcessingMode != "sandbox" {
		x.t.Fatal("the sandbox says that something is final")
	}
	return out
}

// parts compares every part at once: outcome, provider, ledger, funds, settlement, bank and what is missing.
func (x fixture) parts(id, want string) store.Truth {
	x.t.Helper()
	v := x.truth(id)
	if got := fmt.Sprint(v.Outcome, " ", v.Provider.State, " ", v.Ledger.State, " ", v.Funds.State, " ", v.Settlement.State, " ", v.Bank.State, ": ", strings.Join(v.WaitingFor, " ")); got != want {
		x.t.Fatalf("got  %s\nwant %s", got, want)
	}
	return v
}

// A payment on its whole way to the shop's bank: it succeeded long before it is settled, and no part speaks for another.
func TestEveryPartOfAPaymentHasItsOwnStatus(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	in := intent("payment")
	in.AmountMinor = 1_000_000
	made, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	if e != nil {
		t.Fatal(e)
	}
	id := made.ID
	x.parts(id, "open not_asked not_booked none none none: provider")
	if _, e = x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), id); e != nil {
		t.Fatal(e)
	}
	v := x.parts(id, "succeeded simulated booked later waiting not_matched: settlement bank_statement")
	if len(v.Ledger.Entries) != 2 || v.Funds.On == "" || v.Settlement.Due != v.Funds.On || v.Provider.Provider != nil {
		t.Fatalf("%+v", v)
	}
	x = x.later()
	x.parts(id, "succeeded simulated booked available waiting not_matched: settlement bank_statement")

	failed := x.answers(x.starts("985000").ID, provider.Failed)
	v = x.parts(id, "succeeded simulated booked available waiting not_matched: settlement bank_statement")
	if v.Settlement.LastFailure == nil || *v.Settlement.LastFailure != "Account closed" || v.Settlement.SettlementID != nil {
		t.Fatalf("%+v", v.Settlement)
	}
	s := x.starts("985000")
	v = x.parts(id, "succeeded simulated booked available processing not_matched: settlement bank_statement")
	if *v.Settlement.SettlementID != s.ID || s.ID == failed.ID {
		t.Fatalf("%+v", v.Settlement)
	}
	x.answers(s.ID, provider.Succeeded)
	v = x.parts(id, "succeeded simulated booked paid_out paid not_matched: bank_statement")
	if v.Settlement.PaidAt == nil || *v.Settlement.Reference != s.Reference {
		t.Fatalf("%+v", v.Settlement)
	}
	made2 := x.imports(x.sample())
	v = x.parts(id, "succeeded simulated booked paid_out reconciled matched: ")
	if *v.Bank.StatementID != made2.ID || v.Bank.Line == nil || v.Bank.Day == nil {
		t.Fatalf("%+v", v.Bank)
	}
	// Money that goes back later is its own part, and changes nothing that was true before.
	x.fund(500_000)
	if _, e = x.dispute(id, 400); e != nil {
		t.Fatal(e)
	}
	if v = x.parts(id, "succeeded simulated booked paid_out reconciled matched: dispute"); v.Returned.DisputedMinor != 400 || v.Returned.DisputeState != "evidence_required" {
		t.Fatalf("%+v", v.Returned)
	}
	if _, e = x.f.AcceptDispute(ctx, x.As("owner"), v.Returned.DisputeID); e != nil {
		t.Fatal(e)
	}
	if v = x.parts(id, "succeeded simulated booked paid_out reconciled matched: "); len(v.Ledger.Entries) != 3 || v.Ledger.Entries[2].Kind != "dispute" {
		t.Fatalf("%+v", v.Ledger)
	}
}

func TestTheStatusOfARefund(t *testing.T) {
	x := setup(t).later()
	pay := x.paid()
	refund, e := x.refund(pay.ID, 400_000)
	if e != nil {
		t.Fatal(e)
	}
	x.parts(refund.ID, "open not_asked not_booked held none none: approval")
	x.parts(pay.ID, "succeeded simulated booked available waiting not_matched: settlement bank_statement refund")
	x.decide(refund.ID, "approved")
	x.parts(refund.ID, "open not_asked not_booked held none none: provider")
	testdb.Execute(t, x.ID, refund.ID)
	v := x.parts(refund.ID, "succeeded confirmed booked sent none not_matched: bank_statement")
	if v.Provider.Provider == nil || v.Provider.Reference == nil || v.Provider.AnsweredAt == nil || v.Provider.Reason != nil {
		t.Fatalf("%+v", v.Provider)
	}
	if v = x.truth(pay.ID); v.Returned.RefundedMinor != 400_000 || v.Returned.RefundPendingMinor != 0 {
		t.Fatalf("%+v", v.Returned)
	}
	// Turned down: nobody was asked, and the money is free again.
	other, e := x.refund(pay.ID, 100)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(other.ID, "rejected")
	x.parts(other.ID, "failed not_asked not_booked released none none: ")
	// Stopped by ourselves is not an answer of the bank.
	last, e := x.refund(pay.ID, 100)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(last.ID, "approved")
	x.overdue(last.ID)
	if e = testdb.Executions(t).Expire(ctx, 1000); e != nil {
		t.Fatal(e)
	}
	x.wantClosed(last.ID, "failed", "expired")
	x.parts(last.ID, "failed not_asked not_booked released none none: ")
}

func TestTheStatusOfACardPayment(t *testing.T) {
	x := setup(t)
	l, s := x.opened()
	if a, _, e := x.card(l, latePaid); e != nil || a != store.Pending {
		t.Fatal(a, e)
	}
	v := x.parts(s.PaymentID, "open asked not_booked none none none: provider")
	if v.Provider.Provider == nil || v.Provider.AnsweredAt != nil {
		t.Fatalf("%+v", v.Provider)
	}
	x.resolve()
	v = x.parts(s.PaymentID, "succeeded confirmed booked later waiting not_matched: settlement bank_statement")
	if v.Provider.Reference == nil || v.Provider.AnsweredAt == nil {
		t.Fatalf("%+v", v.Provider)
	}
	// A late message that says the opposite changes nothing, but it does not go unseen.
	var key string
	if e := x.migrator.QueryRow(ctx, "select key from cufs.provider_requests where payment_id=$1 and capability='card'", s.PaymentID).Scan(&key); e != nil {
		t.Fatal(e)
	}
	m := provider.Message{EventID: testdb.Key(), Kind: provider.AboutRequest, About: key, Status: provider.Failed}
	if _, e := x.tells(m); e != nil {
		t.Fatal(e)
	}
	if _, e := x.migrator.Exec(ctx, "select cufs.handle_message(id) from cufs.provider_messages where event_id=$1", m.EventID); e != nil {
		t.Fatal(e)
	}
	v = x.parts(s.PaymentID, "succeeded confirmed booked later waiting not_matched: settlement bank_statement investigation")
	if fmt.Sprint(v.Provider.Conflicts) != "[contradiction]" {
		t.Fatal(v.Provider.Conflicts)
	}
}

func TestTheStatusOfABankTransfer(t *testing.T) {
	x := setup(t)
	bank := testdb.Bank("simulator")
	l, s := x.opened()
	if a, _, e := x.card(l, "4000000000000002"); e != nil || a == store.Pending {
		t.Fatal(a, e)
	}
	x.parts(s.PaymentID, "open refused not_booked none none none: provider") // the customer may still pay another way
	got, e := x.f.PayByTransfer(ctx, l)
	if e != nil {
		t.Fatal(e)
	}
	x.credits(provider.Message{EventID: testdb.Key(), About: bank.CreditReference(got.TransferAccount, 2000, "1")})
	if v := x.parts(s.PaymentID, "open waiting not_booked none none none: provider"); *v.Provider.Received != 2000 {
		t.Fatalf("%+v", v.Provider)
	}
	x.credits(provider.Message{EventID: testdb.Key(), About: bank.CreditReference(got.TransferAccount, 3000, "2")})
	if v := x.parts(s.PaymentID, "succeeded confirmed booked later waiting not_matched: settlement bank_statement"); *v.Provider.Received != 5000 || v.Provider.Reason != nil {
		t.Fatalf("%+v", v.Provider)
	}
	// Nobody's bank confirmed a transfer that was only pretended.
	l, s = x.opened()
	if _, _, e = x.card(l, "4000000000000002"); e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.PayByTransfer(ctx, l); e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.CustomerSimulateTransfer(ctx, l); e != nil {
		t.Fatal(e)
	}
	if v := x.parts(s.PaymentID, "succeeded simulated booked later waiting not_matched: settlement bank_statement"); v.Provider.Reason != nil || v.Provider.Provider != nil {
		t.Fatalf("%+v", v.Provider)
	}
}

func TestTheStatusShowsReversalsAndSplits(t *testing.T) {
	x := setup(t).later()
	pay := x.paid().ID
	x.mustSplit(pay, to(x.recipientID(), 5000))
	v := x.truth(pay)
	if len(v.Ledger.Entries) != 3 || v.Ledger.State != "booked" || v.Ledger.Entries[2].Kind != "split" || v.Ledger.Entries[2].AmountMinor != 5000 {
		t.Fatalf("%+v", v.Ledger)
	}
	change := x.change("maker", "reversal", x.entry("split", pay), 0)
	v = x.truth(pay)
	if n := len(v.Ledger.Entries); n != 4 || v.Ledger.State != "booked" || v.Ledger.Entries[3].Reverses == nil || *v.Ledger.Entries[3].Reverses != v.Ledger.Entries[2].EntryID {
		t.Fatalf("%+v %+v", v.Ledger, change)
	}
}

// All parts are of one moment: while a payment is confirmed, nobody sees it succeeded without its entries.
func TestNoPartRunsAhead(t *testing.T) {
	x := setup(t)
	for range 8 {
		id := x.create("payment").ID
		var all sync.WaitGroup
		stop := make(chan struct{})
		for range 3 {
			all.Go(func() {
				for {
					v, e := x.f.Truth(ctx, x.As("owner"), id)
					if e != nil || (v.Outcome == "succeeded") != (v.Ledger.State == "booked") {
						t.Error(v.Outcome, v.Ledger.State, e)
						return
					}
					select {
					case <-stop:
						return
					default:
					}
				}
			})
		}
		if _, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), id); e != nil {
			t.Error(e)
		}
		time.Sleep(20 * time.Millisecond)
		close(stop)
		all.Wait()
	}
}

// What was paid out and came back is not shown as paid.
func TestTheStatusShowsMoneyThatWasSentBack(t *testing.T) {
	x := setup(t).later()
	x.bank("4821")
	pay := x.paid()
	refund, e := x.refund(pay.ID, 1000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	testdb.Execute(t, x.ID, refund.ID)
	done, e := x.pays(x.As("owner"), "984000")
	if e != nil {
		t.Fatal(e)
	}
	x.parts(pay.ID, "succeeded simulated booked paid_out paid not_matched: bank_statement")
	x.change("sandbox_operator", "reversal", x.entry("refund", refund.ID), 0)
	x.parts(refund.ID, "succeeded confirmed reversed sent_back none not_matched: ")
	x.change("sandbox_operator", "reversal", x.entry("settlement", done.ID), 0)
	x.parts(pay.ID, "succeeded simulated booked available sent_back not_matched: bank_statement")
}
