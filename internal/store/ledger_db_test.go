package store_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func (x fixture) recipientID() string {
	x.t.Helper()
	out, _, e := x.f.CreateRecipient(ctx, x.As("maker"), store.NewRecipient{Bank: banks.List[0], Holder: "ADA TEST", Last4: "4821", Reference: testdb.Key()})
	if e != nil {
		x.t.Fatal(e)
	}
	return out.ID
}
func to(recipient string, amount int64) financial.Share {
	return financial.Share{To: "recipient", RecipientID: recipient, AmountMinor: amount}
}
func (x fixture) split(payment string, shares ...financial.Share) (store.Split, error) {
	out, _, e := x.f.SplitPayment(ctx, x.As("maker"), payment, shares, testdb.Key())
	return out, e
}
func (x fixture) mustSplit(payment string, shares ...financial.Share) store.Split {
	x.t.Helper()
	out, e := x.split(payment, shares...)
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}
func (x fixture) payShares(recipient string, amount int64) (string, error) {
	in := intent("transfer")
	in.AmountMinor, in.RecipientID, in.FromShares = amount, recipient, true
	out, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	return out.ID, e
}
func (x fixture) ask(role, kind, entry string, amount int64) (store.LedgerRequest, error) {
	out, _, e := x.f.RequestLedgerChange(ctx, x.As(role), financial.LedgerRequest{Kind: kind, EntryID: entry, AmountMinor: amount, Reason: "Test"}, testdb.Key())
	return out, e
}

// change asks for a change of the ledger, and another person approves it.
func (x fixture) change(role, kind, entry string, amount int64) store.LedgerRequest {
	x.t.Helper()
	q, e := x.ask(role, kind, entry, amount)
	if e == nil {
		q, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "approved", "ok")
	}
	if e != nil || q.State != "approved" || q.PostingID == nil {
		x.t.Fatalf("%s: %+v %v", kind, q, e)
	}
	return q
}
func (x fixture) wantReceiver(id, total, available, pending, held string) {
	x.t.Helper()
	b, e := x.f.ReceiverBalance(ctx, x.As("auditor"), id)
	if e != nil || b.Total != total || b.Available != available || b.Pending != pending || b.Held != held {
		x.t.Fatalf("%+v %v", b, e)
	}
}

// wantBooks checks what every account has, and that all debits are all credits.
func (x fixture) wantBooks(want map[string]string) {
	x.t.Helper()
	list, e := x.f.LedgerAccounts(ctx, x.As("auditor"))
	if e != nil {
		x.t.Fatal(e)
	}
	var sum int64
	got := map[string]string{}
	for _, a := range list {
		var d, c int64
		fmt.Sscan(a.Debits, &d)
		fmt.Sscan(a.Credits, &c)
		sum += d - c
		if a.Balance != "0" {
			got[a.Code] = a.Balance
		}
	}
	if sum != 0 || fmt.Sprint(got) != fmt.Sprint(want) {
		x.t.Fatalf("books %v, want %v; debits less credits %d", got, want, sum)
	}
}

// entry gives the ledger entry of one kind of a record.
func (x fixture) entry(kind, source string) string {
	x.t.Helper()
	list, _, e := x.f.LedgerEntries(ctx, x.As("auditor"), store.LedgerFilter{Kind: kind, Limit: 100})
	if e != nil {
		x.t.Fatal(e)
	}
	for _, l := range list {
		if l.SourceID != nil && *l.SourceID == source {
			return l.ID
		}
	}
	x.t.Fatalf("no %s entry of %s in %v", kind, source, list)
	return ""
}

// A patient pays ₦10,000.00: ₦8,500.00 is the doctor's, ₦500.00 is for tax, and ₦150.00 is the fee.
func TestASplitPaymentFromStartToEnd(t *testing.T) {
	x := setup(t)
	doctor := x.recipientID()
	pay := x.paid()
	s := x.mustSplit(pay.ID, to(doctor, 850_000), financial.Share{To: "tax", AmountMinor: 50_000})
	if s.Amount != 900_000 || s.PaymentID != pay.ID || s.Reversed {
		t.Fatalf("%+v", s)
	}
	x.wantBooks(map[string]string{financial.Clearing: "1000000", financial.FeeIncome: "15000", financial.Merchant: "85000", financial.Receiver: "850000", financial.Tax: "50000"})
	// The share is on its way for as long as the payment is.
	x.wantReceiver(doctor, "850000", "0", "850000", "0")
	x.wantMoney("85000", "0", "0")
	_, e := x.payShares(doctor, 1)
	wantErr(t, e, store.ErrNotEnoughFunds)

	x = x.later()
	x.bank("4821")
	x.wantReceiver(doctor, "850000", "850000", "0", "0")
	x.wantMoney("85000", "85000", "0")
	payout, e := x.payShares(doctor, 800_000)
	if e != nil {
		t.Fatal(e)
	}
	x.wantReceiver(doctor, "850000", "50000", "0", "800000")
	x.wantMoney("85000", "85000", "0") // it holds none of the shop's own money
	_, e = x.payShares(doctor, 50_001)
	wantErr(t, e, store.ErrNotEnoughFunds)
	x.decide(payout, "approved")
	testdb.Execute(t, x.ID, payout)
	if i := x.wantState(payout, "succeeded"); !i.FromShares {
		t.Fatalf("%+v", i)
	}
	x.wantReceiver(doctor, "50000", "50000", "0", "0")
	x.wantBooks(map[string]string{financial.Clearing: "200000", financial.FeeIncome: "15000", financial.Merchant: "85000", financial.Receiver: "50000", financial.Tax: "50000"})
	if got, _ := x.f.Get(ctx, x.As("maker"), pay.ID); got.SharedMinor != 900_000 {
		t.Fatalf("%+v", got)
	}

	done, e := x.pays(x.As("owner"), "85000")
	if e != nil || done.Gross != "1000000" || done.Fees != "15000" || done.Adjustments != "-900000" || done.Earlier != "0" || done.Transfers != "0" {
		t.Fatalf("%+v %v", done, e)
	}
	x.wantMoney("0", "0", "0")
}

func TestSplitLimits(t *testing.T) {
	x := setup(t).later()
	doctor := x.recipientID()
	pay := x.paid() // the shop has 985000 of it
	_, e := x.split(pay.ID, to(doctor, 985_001))
	wantErr(t, e, store.ErrSharesExceedPayment)
	if _, e = x.refund(pay.ID, 100_000); e != nil {
		t.Fatal(e)
	}
	_, e = x.split(pay.ID, to(doctor, 885_001)) // what a refund takes cannot be shared
	wantErr(t, e, store.ErrSharesExceedPayment)
	x.mustSplit(pay.ID, to(doctor, 800_000))
	_, e = x.split(pay.ID, to(doctor, 85_001))
	wantErr(t, e, store.ErrSharesExceedPayment)
	x.mustSplit(pay.ID, to(doctor, 85_000)) // a second split takes the rest
	x.wantReceiver(doctor, "885000", "885000", "0", "0")
	x.wantMoney("100000", "0", "100000")

	open := x.create("payment")
	_, e = x.split(open.ID, to(doctor, 1))
	wantErr(t, e, store.ErrNotSplittable)
	_, e = x.split(pay.ID, to(testdb.NewTenant(t, x.migrator).ID, 1))
	wantErr(t, e, store.ErrSharesExceedPayment)
	other := x.confirmed()
	_, e = x.split(other.ID, to("11111111-1111-4111-8111-111111111111", 1))
	wantErr(t, e, store.ErrRecipientNotFound)
	if _, e = x.f.DisableRecipient(ctx, x.As("maker"), doctor); e != nil {
		t.Fatal(e)
	}
	_, e = x.split(other.ID, to(doctor, 1))
	wantErr(t, e, store.ErrRecipientDisabled)
	_, _, e = x.f.SplitPayment(ctx, x.As("checker"), other.ID, []financial.Share{{To: "tax", AmountMinor: 1}}, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
}

// Money that the shop used already cannot be given to somebody else as well.
func TestASplitNeedsMoneyThatIsStillThere(t *testing.T) {
	x := setup(t).later()
	doctor := x.recipientID()
	pay := x.paid()
	if _, e := x.transfer(985_000); e != nil {
		t.Fatal(e)
	}
	_, e := x.split(pay.ID, to(doctor, 1))
	wantErr(t, e, store.ErrNotEnoughFunds)
}

func TestSplitsAndPayoutsTakeTurns(t *testing.T) {
	x := setup(t)
	doctor, key := x.recipientID(), testdb.Key()
	pay := x.paid()
	count := func(errs []error, allowed error) (ok int) {
		for _, e := range errs {
			if e == nil {
				ok++
			} else if !errors.Is(e, allowed) {
				t.Fatal(e)
			}
		}
		return
	}
	// The same request at the same moment is one split; different ones never share out more than there is.
	if n := count(race(func(int) error {
		_, _, e := x.f.SplitPayment(ctx, x.As("maker"), pay.ID, []financial.Share{to(doctor, 100_000)}, key)
		return e
	}), nil); n != parallel {
		t.Fatal(n)
	}
	_, _, e := x.f.SplitPayment(ctx, x.As("maker"), pay.ID, []financial.Share{to(doctor, 100_001)}, key)
	wantErr(t, e, store.ErrConflict)
	x.wantReceiver(doctor, "100000", "0", "100000", "0")
	if n := count(race(func(int) error { _, e := x.split(pay.ID, to(doctor, 300_000)); return e }), store.ErrSharesExceedPayment); n != 2 {
		t.Fatal(n)
	}
	x = x.later()
	if n := count(race(func(int) error { _, e := x.payShares(doctor, 300_000); return e }), store.ErrNotEnoughFunds); n != 2 {
		t.Fatal(n)
	}
	x.wantReceiver(doctor, "700000", "100000", "0", "600000")
}

func TestReversingASplit(t *testing.T) {
	x := setup(t)
	doctor := x.recipientID()
	pay := x.paid()
	s := x.mustSplit(pay.ID, to(doctor, 850_000), financial.Share{To: "tax", AmountMinor: 50_000})
	q, e := x.ask("maker", "reversal", s.ID, 0)
	if e != nil || q.Amount != 900_000 || q.State != "approval_pending" {
		t.Fatalf("%+v %v", q, e)
	}
	x.wantReceiver(doctor, "850000", "0", "850000", "0") // asking changes nothing
	_, e = x.ask("maker", "reversal", s.ID, 0)
	wantErr(t, e, store.ErrAlreadyReversed)
	_, e = x.f.DecideLedgerChange(ctx, x.As("maker"), q.ID, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	if q, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	if again, e := x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "approved", "ok"); e != nil || *again.PostingID != *q.PostingID {
		t.Fatal(again, e)
	}
	_, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "rejected", "ok")
	wantErr(t, e, store.ErrConflict)
	x.wantReceiver(doctor, "0", "0", "0", "0")
	x.wantMoney("985000", "0", "0")
	x.wantBooks(map[string]string{financial.Clearing: "1000000", financial.FeeIncome: "15000", financial.Merchant: "985000"})
	if list, e := x.f.Splits(ctx, x.As("auditor"), pay.ID); e != nil || len(list) != 1 || !list[0].Reversed {
		t.Fatalf("%+v %v", list, e)
	}
	_, e = x.ask("maker", "reversal", *q.PostingID, 0)
	wantErr(t, e, store.ErrNotReversible)
	_, e = x.ask("maker", "reversal", x.entry("payment", pay.ID), 0)
	wantErr(t, e, store.ErrUseRefund)
	_, e = x.ask("maker", "reversal", doctor, 0)
	wantErr(t, e, store.ErrNotFound)

	// The money can be shared again. What a receiver was paid cannot be taken back.
	again := x.mustSplit(pay.ID, to(doctor, 985_000))
	x = x.later()
	late, e := x.ask("maker", "reversal", again.ID, 0)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = x.payShares(doctor, 1); e != nil {
		t.Fatal(e)
	}
	_, e = x.f.DecideLedgerChange(ctx, x.As("checker"), late.ID, "approved", "ok")
	wantErr(t, e, store.ErrNotEnoughFunds)
	if late, e = x.f.DecideLedgerChange(ctx, x.As("checker"), late.ID, "rejected", "paid out"); e != nil || late.PostingID != nil {
		t.Fatal(late, e)
	}
	if _, e = x.ask("maker", "reversal", again.ID, 0); !errors.Is(e, store.ErrNotEnoughFunds) { // allowed to ask again after a no
		t.Fatal(e)
	}
}

// What the bank or CosmicForge Pay did is corrected by who plays them: a payout that came back, and a fee given back.
func TestReversingWhatOthersDid(t *testing.T) {
	x := setup(t).later()
	x.bank("4821")
	doctor := x.recipientID()
	pay := x.paid()
	x.mustSplit(pay.ID, to(doctor, 500_000))
	payout, e := x.payShares(doctor, 500_000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(payout, "approved")
	testdb.Execute(t, x.ID, payout)
	x.wantReceiver(doctor, "0", "0", "0", "0")
	_, e = x.ask("maker", "reversal", x.entry("transfer", payout), 0)
	wantErr(t, e, store.ErrForbidden)
	x.change("sandbox_operator", "reversal", x.entry("transfer", payout), 0)
	x.wantReceiver(doctor, "500000", "500000", "0", "0")

	x.change("sandbox_operator", "reversal", x.entry("fee", pay.ID), 0)
	x.wantMoney("500000", "500000", "0")
	// Without a fee there is nothing that a refund may leave the shop short of.
	_, e = x.refund(pay.ID, 500_001)
	wantErr(t, e, store.ErrNotEnoughFunds)
	done, e := x.pays(x.As("owner"), "500000")
	if e != nil || done.Adjustments != "-485000" || done.Earlier != "0" { // 15000 back, 500000 to the doctor
		t.Fatalf("%+v %v", done, e)
	}
	x.wantMoney("0", "0", "0")
	x.change("sandbox_operator", "reversal", x.entry("settlement", done.ID), 0) // the bank sent it back
	x.wantMoney("500000", "500000", "0")
}

func TestMovesBetweenAccounts(t *testing.T) {
	x := setup(t).later()
	x.paid()
	x.change("maker", "set_aside_reserve", "", 300_000)
	x.change("maker", "set_aside_tax", "", 100_000)
	x.wantMoney("585000", "585000", "0")
	_, e := x.ask("maker", "release_reserve", "", 300_001)
	wantErr(t, e, store.ErrNotEnoughFunds)
	_, e = x.ask("maker", "set_aside_tax", "", 585_001)
	wantErr(t, e, store.ErrNotEnoughFunds)
	_, e = x.ask("maker", "pay_tax", "", 1)
	wantErr(t, e, store.ErrForbidden)
	_, e = x.ask("sandbox_operator", "set_aside_tax", "", 1)
	wantErr(t, e, store.ErrForbidden)
	_, e = x.ask("developer", "set_aside_tax", "", 1)
	wantErr(t, e, store.ErrForbidden)
	server := identity.Principal{Issuer: "key", Subject: "server", Role: identity.KeyRole, TenantID: x.ID}
	_, _, e = x.f.RequestLedgerChange(ctx, server, financial.LedgerRequest{Kind: "set_aside_tax", AmountMinor: 1, Reason: "x"}, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	x.change("maker", "release_reserve", "", 50_000)
	x.change("sandbox_operator", "pay_tax", "", 60_000)
	x.change("maker", "release_tax", "", 40_000)
	x.change("sandbox_operator", "provider_fee", "", 2_000)
	x.change("sandbox_operator", "money_found", "", 9_000)
	x.change("sandbox_operator", "money_matched", "", 5_000)
	x.change("sandbox_operator", "money_returned", "", 4_000)
	_, e = x.ask("sandbox_operator", "money_matched", "", 1)
	wantErr(t, e, store.ErrNotEnoughFunds)
	x.wantMoney("680000", "680000", "0")
	x.wantBooks(map[string]string{financial.Clearing: "943000", financial.FeeIncome: "15000", financial.Merchant: "680000", financial.Reserve: "250000", financial.ProviderFees: "2000"})
	list, total, e := x.f.LedgerRequests(ctx, x.As("auditor"), "approved", 5, 0)
	if e != nil || total != 9 || len(list) != 5 || list[0].Kind != "money_returned" {
		t.Fatal(total, list, e)
	}
}

// Money set aside from a payment that is on its way is not usable earlier by taking it back.
func TestSetAsideMoneyIsOnItsWayToo(t *testing.T) {
	x := setup(t)
	x.mustSplit(x.paid().ID, financial.Share{To: "reserve", AmountMinor: 100_000})
	_, e := x.ask("maker", "release_reserve", "", 1)
	wantErr(t, e, store.ErrNotEnoughFunds)
	x = x.later()
	x.change("maker", "release_reserve", "", 100_000)
	x.wantMoney("985000", "985000", "0")
}

// Several batches with shares, before and after a settlement: together they are always the money that is not held.
func TestSettlementsCountShares(t *testing.T) {
	x := setup(t)
	x.bank("4821")
	doctor := x.recipientID()
	old := x.fund(1_000_000)
	pay := x.paid()
	x.mustSplit(pay.ID, to(doctor, 800_000))
	list, _ := x.settlements(store.SettlementFilter{})
	if len(list) != 2 || list[0].Amount != "185000" || list[0].Adjustments != "-800000" || list[1].Amount != "1000000" || list[1].Earlier != "0" {
		t.Fatalf("%+v", list)
	}
	done, e := x.pays(x.As("owner"), "1000000")
	if e != nil || done.Adjustments != "0" {
		t.Fatalf("%+v %v", done, e)
	}
	// A payment that was settled can still be shared, from what the shop has now.
	_, e = x.split(old, to(doctor, 1000))
	wantErr(t, e, store.ErrNotEnoughFunds)
	x = x.later()
	x.mustSplit(old, to(doctor, 1000))
	list, _ = x.settlements(store.SettlementFilter{State: "ready"})
	if len(list) != 1 || list[0].Amount != "184000" || list[0].Adjustments != "-801000" || list[0].Earlier != "0" {
		t.Fatalf("%+v", list)
	}
	if _, e = x.pays(x.As("owner"), "184000"); e != nil {
		t.Fatal(e)
	}
	x.wantMoney("0", "0", "0")
	x.wantReceiver(doctor, "801000", "801000", "0", "0")
}

func TestClosingAPeriod(t *testing.T) {
	x := setup(t)
	// The last day that can be closed: Lagos is an hour ahead, and a day stays open ten minutes longer.
	yesterday := time.Now().UTC().Add(50*time.Minute).AddDate(0, 0, -1).Format(time.DateOnly)
	_, e := x.f.ClosePeriod(ctx, x.As("owner"), yesterday)
	wantErr(t, e, store.ErrCannotClose) // nothing was posted yet
	x.fund(700)                         // ten days ago
	_, e = x.f.ClosePeriod(ctx, x.As("maker"), yesterday)
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.ClosePeriod(ctx, x.As("owner"), time.Now().UTC().Add(time.Hour).Format(time.DateOnly))
	wantErr(t, e, store.ErrCannotClose) // today is not over
	week := time.Now().UTC().Add(time.Hour).AddDate(0, 0, -7).Format(time.DateOnly)
	first, e := x.f.ClosePeriod(ctx, x.As("owner"), week)
	if e != nil || first.Entries != 1 || first.To != week {
		t.Fatalf("%+v %v", first, e)
	}
	_, e = x.f.ClosePeriod(ctx, x.As("owner"), week)
	wantErr(t, e, store.ErrCannotClose)
	second, e := x.f.ClosePeriod(ctx, x.As("owner"), yesterday)
	if e != nil || second.Entries != 0 || second.From <= first.To {
		t.Fatalf("%+v %v", second, e)
	}
	if n := x.count("ledger_period_balances"); n != 4 {
		t.Fatal(n)
	}
	// Nothing can be put on a closed day; today goes on.
	ten := `insert into cufs.postings(tenant_id,mode,kind,payment_id,created_by,request_key,request_hash,created_at) values($1,'sandbox','split',$2,'x',repeat('k',12),repeat('0',64),now()-interval '10 days')`
	wantCode(t, x.exec(x.migrator, ten, x.ID, x.entry("payment", x.paid().ID)), raised)
	list, total, e := x.f.LedgerPeriods(ctx, x.As("auditor"), 1, 0)
	if e != nil || total != 2 || len(list) != 1 || list[0].ID != second.ID {
		t.Fatal(total, list, e)
	}
	lines, e := x.f.ExportLedger(ctx, x.As("auditor"), "2000-01-01", yesterday)
	if e != nil || len(lines) != 2 || lines[0].Side != "debit" || lines[0].Amount != 700 || lines[0].Code != financial.Clearing {
		t.Fatalf("%+v %v", lines, e)
	}
	// Other shops have periods of their own.
	other := setup(t)
	other.fund(1)
	if _, e = other.f.ClosePeriod(ctx, other.As("owner"), week); e != nil {
		t.Fatal(e)
	}
}

// Whoever writes to the database directly is stopped as well.
func TestTheDatabaseProtectsPostings(t *testing.T) {
	x := setup(t).later()
	doctor := x.recipientID()
	pay := x.paid()
	s := x.mustSplit(pay.ID, to(doctor, 500_000))
	id := map[string]string{}
	list, _ := x.f.LedgerAccounts(ctx, x.As("auditor"))
	for _, a := range list {
		id[a.Code] = *a.ID
	}
	type l struct {
		code, side string
		amount     int64
	}
	post := func(kind, payment, request, reverses string, lines ...l) error {
		return store.Scoped(ctx, x.api, x.ID, func(tx pgx.Tx) error {
			var posting string
			key := testdb.Key()
			if e := tx.QueryRow(ctx, `insert into cufs.postings(tenant_id,mode,kind,payment_id,request_id,reverses,created_by,request_key,request_hash)
    values($1,'sandbox',$2,nullif($3,'')::uuid,nullif($4,'')::uuid,nullif($5,'')::uuid,'x',case when $2='split' then $6 end,case when $2='split' then repeat('0',64) end) returning id::text`, x.ID, kind, payment, request, reverses, key).Scan(&posting); e != nil {
				return e
			}
			for i, y := range lines {
				if _, e := tx.Exec(ctx, "insert into cufs.posting_lines(tenant_id,mode,posting_id,line,account_id,side,amount_minor) values($1,'sandbox',$2,$3,$4,$5,$6)", x.ID, posting, i+1, id[y.code], y.side, y.amount); e != nil {
					return e
				}
			}
			return nil
		})
	}
	shop, them := l{financial.Merchant, "debit", 100}, l{financial.Receiver, "credit", 100}
	if e := post("split", pay.ID, "", "", shop, them); e != nil {
		t.Fatal("a right one must pass, or the others prove nothing:", e)
	}
	for name, e := range map[string]error{
		"no lines":       post("split", pay.ID, "", ""),
		"one line":       post("split", pay.ID, "", "", shop),
		"unbalanced":     post("split", pay.ID, "", "", shop, l{financial.Receiver, "credit", 101}),
		"too much":       post("split", pay.ID, "", "", l{financial.Merchant, "debit", 900_000}, l{financial.Receiver, "credit", 900_000}),
		"wrong way":      post("split", pay.ID, "", "", l{financial.Receiver, "debit", 100}, l{financial.Merchant, "credit", 100}),
		"to the fees":    post("split", pay.ID, "", "", shop, l{financial.FeeIncome, "credit", 100}),
		"line afterward": x.exec(x.api, "insert into cufs.posting_lines(tenant_id,mode,posting_id,line,account_id,side,amount_minor) values($1,'sandbox',$2,9,$3,'debit',1)", x.ID, s.ID, id[financial.Clearing]),
	} {
		if testdb.Code(e) != raised {
			t.Errorf("%s: %v", name, e)
		}
	}
	// A request that nobody approved, or that was approved for something else, moves nothing.
	q, e := x.ask("maker", "set_aside_tax", "", 100)
	if e != nil {
		t.Fatal(e)
	}
	r, e := x.ask("maker", "reversal", s.ID, 0)
	if e != nil {
		t.Fatal(e)
	}
	back := []l{{financial.Merchant, "credit", 500_000}, {financial.Receiver, "debit", 500_000}}
	wantCode(t, post("move", "", q.ID, "", shop, them), raised)
	wantCode(t, post("reversal", pay.ID, r.ID, s.ID, back...), raised)
	wantCode(t, x.exec(x.api, "update cufs.ledger_requests set state='approved',checker='y',decision_reason='x',decided_at=now() where id=$1", q.ID), raised) // approved without a posting
	wantCode(t, x.exec(x.api, "update cufs.ledger_requests set amount_minor=1 where id=$1", q.ID), denied)
	wantCode(t, x.exec(x.migrator, "update cufs.ledger_requests set amount_minor=1 where id=$1", q.ID), raised)
	for _, table := range []string{"postings", "posting_lines"} {
		wantCode(t, x.exec(x.migrator, "delete from cufs."+table), raised)
		wantCode(t, x.exec(x.migrator, "update cufs."+table+" set mode=mode"), raised)
		wantCode(t, x.exec(x.api, "delete from cufs."+table), denied)
		wantCode(t, x.exec(testdb.Worker(t), "select 1 from cufs."+table), denied)
	}
	wantCode(t, x.exec(x.api, "insert into cufs.ledger_periods(tenant_id,mode,from_day,to_day,entries,closed_by) values($1,'sandbox','2020-01-01','2020-01-02',0,'x')", x.ID), denied)
	wantCode(t, x.exec(testdb.Worker(t), "select cufs.close_period('2020-01-01','x')"), denied)
	// The view shows a shop only its own lines.
	other := testdb.NewTenant(t, x.migrator)
	if e = store.Scoped(ctx, x.api, other.ID, func(tx pgx.Tx) error {
		var n int
		if e := tx.QueryRow(ctx, "select count(*) from cufs.ledger_lines").Scan(&n); e != nil || n != 0 {
			return fmt.Errorf("%d lines of another shop: %w", n, e)
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
}

func TestLedgerEntriesAreListed(t *testing.T) {
	x := setup(t)
	x.fund(700)
	pay := x.paid()
	s := x.mustSplit(pay.ID, financial.Share{To: "tax", AmountMinor: 100})
	list, total, e := x.f.LedgerEntries(ctx, x.As("auditor"), store.LedgerFilter{Limit: 2})
	if e != nil || total != 4 || len(list) != 2 || list[0].ID != s.ID || list[0].Kind != "split" || *list[0].SourceID != pay.ID {
		t.Fatal(total, list, e)
	}
	today := time.Now().UTC().Add(time.Hour).Format(time.DateOnly)
	list, total, e = x.f.LedgerEntries(ctx, x.As("auditor"), store.LedgerFilter{From: today, To: today, Limit: 10})
	if e != nil || total != 3 || slices.ContainsFunc(list, func(l store.LedgerEntry) bool { return string(l.Lines) == "null" }) {
		t.Fatal(total, list, e)
	}
	nobody := x.As("unknown")
	_, _, e = x.f.LedgerEntries(ctx, nobody, store.LedgerFilter{Limit: 1})
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.LedgerAccounts(ctx, nobody)
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.ExportLedger(ctx, nobody, today, today)
	wantErr(t, e, store.ErrForbidden)
}
