package store_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func (x fixture) askAccount(role, typ, currency, holds string) (store.FinancialAccount, error) {
	in := financial.NewAccount{Type: typ, Currency: currency, Name: "Test " + typ, Reference: testdb.Key(), Holds: holds, Reason: "Test"}
	if typ == financial.Settlement {
		in.Institution = "Test Bank"
	}
	out, _, e := x.f.OpenAccount(ctx, x.As(role), in, testdb.Key())
	return out, e
}

// account opens an account, and a second person approves it where that is needed.
func (x fixture) account(typ, currency, holds string) string {
	x.t.Helper()
	a, e := x.askAccount("maker", typ, currency, holds)
	if e != nil {
		x.t.Fatal(e)
	}
	if a.State == financial.ApprovalPending {
		x.decideChange(a.ID, financial.Approved)
	}
	x.wantAccount(a.ID, financial.Active, "0", "0", "0")
	return a.ID
}
func (x fixture) decideChange(account, decision string) {
	x.t.Helper()
	list, _, e := x.f.AccountChanges(ctx, x.As("auditor"), account, financial.ApprovalPending, 10, 0)
	if e == nil && len(list) == 1 {
		_, e = x.f.DecideAccountChange(ctx, x.As("checker"), list[0].ID, decision, "ok")
	}
	if e != nil || len(list) != 1 {
		x.t.Fatalf("%+v %v", list, e)
	}
}
func (x fixture) changeState(role, id, kind string) error {
	_, _, e := x.f.ChangeAccount(ctx, x.As(role), id, kind, "Test", testdb.Key())
	return e
}
func (x fixture) wantAccount(id, state, balance, available, held string) {
	x.t.Helper()
	a, e := x.f.Account(ctx, x.As("auditor"), id)
	if e != nil || a.State != state || a.Balance != balance || a.Available != available || a.Held != held {
		x.t.Fatalf("%+v %v", a, e)
	}
}
func (x fixture) move(role, kind, from, to string, amount int64, currency string) (store.AccountMove, error) {
	out, _, e := x.f.MoveMoney(ctx, x.As(role), financial.NewMove{Kind: kind, From: from, To: to, AmountMinor: amount, Currency: currency, Reference: testdb.Key(), Reason: "Test"}, testdb.Key())
	return out, e
}
func (x fixture) arrive(from, to string, amount int64, currency string) store.AccountMove {
	x.t.Helper()
	m, e := x.move("sandbox_operator", "funding", from, to, amount, currency)
	if e != nil || m.State != financial.Succeeded {
		x.t.Fatalf("%+v %v", m, e)
	}
	return m
}
func (x fixture) wantPositions(want string) {
	x.t.Helper()
	list, e := x.f.AccountPositions(ctx, x.As("auditor"))
	got := ""
	for _, p := range list {
		got += fmt.Sprintf("%s %s %s/%s %s;", p.Currency, p.Money, p.Held, p.Owed, p.Difference)
	}
	if e != nil || got != want {
		x.t.Fatalf("%s %v", got, e)
	}
}

func TestOpeningAccounts(t *testing.T) {
	x := setup(t)
	in := financial.NewAccount{Type: financial.Personal, Currency: "NGN", Name: "Ada Test", Reference: "patient-1", Reason: "New patient"}
	key := testdb.Key()
	a, replay, e := x.f.OpenAccount(ctx, x.As(identity.KeyRole), in, key)
	if e != nil || replay || a.State != financial.Active || a.Decimals != 2 || a.Balance != "0" {
		t.Fatalf("%+v %v", a, e)
	}
	// The same request again is the same account; the same key for something else is refused.
	again, replay, e := x.f.OpenAccount(ctx, x.As(identity.KeyRole), in, key)
	if e != nil || !replay || again.ID != a.ID {
		t.Fatalf("%+v %v", again, e)
	}
	other := in
	other.Name = "Somebody else"
	_, _, e = x.f.OpenAccount(ctx, x.As(identity.KeyRole), other, key)
	wantErr(t, e, store.ErrConflict)
	// The app's own number names one account of a type and currency.
	_, _, e = x.f.OpenAccount(ctx, x.As("maker"), in, testdb.Key())
	wantErr(t, e, store.ErrConflict)

	// Money of the company, and where money lies, needs a second person, and never a server.
	for typ, holds := range map[string]string{financial.Treasury: "", financial.Settlement: "company"} {
		_, e = x.askAccount(identity.KeyRole, typ, "NGN", holds)
		wantErr(t, e, store.ErrForbidden)
		a, e := x.askAccount("maker", typ, "NGN", holds)
		if e != nil || a.State != financial.ApprovalPending || a.Waiting == nil {
			t.Fatalf("%+v %v", a, e)
		}
		list, _, _ := x.f.AccountChanges(ctx, x.As("auditor"), a.ID, "", 10, 0)
		_, e = x.f.DecideAccountChange(ctx, x.As("maker"), list[0].ID, financial.Approved, "ok")
		wantErr(t, e, store.ErrForbidden)
		x.decideChange(a.ID, financial.Rejected)
		x.wantAccount(a.ID, financial.Rejected, "0", "0", "0")
		x.account(typ, "NGN", holds)
	}
	for _, role := range []string{"checker", "developer", "auditor", "sandbox_operator"} {
		_, e = x.askAccount(role, financial.Business, "NGN", "")
		wantErr(t, e, store.ErrForbidden)
	}
	// Another shop sees none of it.
	stranger := setup(t)
	_, e = stranger.f.Account(ctx, stranger.As("owner"), a.ID)
	wantErr(t, e, store.ErrAccountMissing)
}

// Two people inside the system: the money at the bank does not move, only whose it is.
func TestMoneyMovesBetweenTwoPeople(t *testing.T) {
	x := setup(t)
	bank, ada, shop := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Personal, "NGN", ""), x.account(financial.Business, "NGN", "")
	x.arrive(bank, ada, 100_000, "NGN")
	m, e := x.move(identity.KeyRole, "transfer", ada, shop, 15_000, "NGN")
	if e != nil || m.State != financial.Succeeded || m.EntryID == nil {
		t.Fatalf("%+v %v", m, e)
	}
	x.wantAccount(ada, financial.Active, "85000", "85000", "0")
	x.wantAccount(shop, financial.Active, "15000", "15000", "0")
	x.wantAccount(bank, financial.Active, "100000", "100000", "0")
	x.wantPositions("NGN customer 100000/100000 0;")
	x.wantBooks(map[string]string{"SIM_SETTLEMENT_ACCOUNT": "100000", "SIM_PERSONAL_ACCOUNT": "85000", "SIM_BUSINESS_ACCOUNT": "15000"})
	_, e = x.move(identity.KeyRole, "transfer", ada, shop, 85_001, "NGN")
	wantErr(t, e, store.ErrNotEnoughFunds)

	// A person of the team needs a second one, and the money is held until then.
	m, e = x.move("maker", "transfer", ada, shop, 50_000, "NGN")
	if e != nil || m.State != financial.ApprovalPending || m.EntryID != nil {
		t.Fatalf("%+v %v", m, e)
	}
	x.wantAccount(ada, financial.Active, "85000", "35000", "50000")
	_, e = x.move(identity.KeyRole, "transfer", ada, shop, 35_001, "NGN")
	wantErr(t, e, store.ErrNotEnoughFunds)
	_, e = x.f.DecideMove(ctx, x.As("maker"), m.ID, financial.Approved, "ok")
	wantErr(t, e, store.ErrForbidden)
	for range 2 { // the same decision twice counts once
		if m, e = x.f.DecideMove(ctx, x.As("checker"), m.ID, financial.Approved, "ok"); e != nil || m.State != financial.Succeeded {
			t.Fatalf("%+v %v", m, e)
		}
	}
	x.wantAccount(ada, financial.Active, "35000", "35000", "0")
	m, _ = x.move("maker", "transfer", ada, shop, 1, "NGN")
	if m, e = x.f.DecideMove(ctx, x.As("checker"), m.ID, financial.Rejected, "no"); e != nil || m.State != financial.Rejected {
		t.Fatalf("%+v %v", m, e)
	}
	x.wantAccount(ada, financial.Active, "35000", "35000", "0")
	// The shop's own balance is something else, and did not change.
	x.wantMoney("0", "0", "0")
}

func TestTransfersAtTheSameMoment(t *testing.T) {
	x := setup(t)
	bank, ada, bola := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Personal, "NGN", ""), x.account(financial.Personal, "NGN", "")
	x.arrive(bank, ada, 300, "NGN")
	var wg sync.WaitGroup
	errs := make([]error, parallel)
	for i := range parallel {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = x.move(identity.KeyRole, "transfer", ada, bola, 100, "NGN") }()
	}
	wg.Wait()
	done := 0
	for _, e := range errs {
		if e == nil {
			done++
		} else {
			wantErr(t, e, store.ErrNotEnoughFunds)
		}
	}
	if done != 3 {
		t.Fatal(done)
	}
	x.wantAccount(ada, financial.Active, "0", "0", "0")
	x.wantAccount(bola, financial.Active, "300", "300", "0")
}

func TestACreditCountsOnce(t *testing.T) {
	x := setup(t)
	bank, ada := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Personal, "NGN", "")
	in := financial.NewMove{Kind: "funding", From: bank, To: ada, AmountMinor: 500, Currency: "NGN", Reference: "BANK-1", Reason: "Transfer in"}
	if _, _, e := x.f.MoveMoney(ctx, x.As("sandbox_operator"), in, testdb.Key()); e != nil {
		t.Fatal(e)
	}
	_, _, e := x.f.MoveMoney(ctx, x.As("sandbox_operator"), in, testdb.Key())
	wantErr(t, e, store.ErrCreditTwice)
	_, _, e = x.f.MoveMoney(ctx, x.As(identity.KeyRole), in, testdb.Key())
	wantErr(t, e, store.ErrForbidden) // no app writes down that money arrived
	x.wantAccount(ada, financial.Active, "500", "500", "0")
}

func TestFreezingAndClosing(t *testing.T) {
	x := setup(t)
	bank, ada, bola := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Personal, "NGN", ""), x.account(financial.Personal, "NGN", "")
	first := x.arrive(bank, ada, 1000, "NGN")
	waiting, e := x.move("maker", "transfer", ada, bola, 400, "NGN")
	if e != nil {
		t.Fatal(e)
	}
	wantErr(t, x.changeState("developer", ada, "freeze"), store.ErrForbidden)
	if e = x.changeState("checker", ada, "freeze"); e != nil { // at once, by one person
		t.Fatal(e)
	}
	x.wantAccount(ada, financial.Frozen, "1000", "0", "400")
	// Nothing goes out, nothing comes in from another account, and what waits cannot be approved.
	_, e = x.move(identity.KeyRole, "transfer", ada, bola, 1, "NGN")
	wantErr(t, e, store.ErrAccountFrozen)
	_, e = x.f.DecideMove(ctx, x.As("checker"), waiting.ID, financial.Approved, "ok")
	wantErr(t, e, store.ErrAccountFrozen)
	_, e = x.ask("sandbox_operator", financial.Reversal, *first.EntryID, 0)
	wantErr(t, e, store.ErrAccountFrozen)
	wantErr(t, x.changeState("maker", ada, "close"), store.ErrAccountFrozen)
	// Money that really arrived is still written down.
	x.arrive(bank, ada, 5, "NGN")
	x.wantAccount(ada, financial.Frozen, "1005", "0", "400")

	// To let it go takes a second person.
	if e = x.changeState("maker", ada, "unfreeze"); e != nil {
		t.Fatal(e)
	}
	x.wantAccount(ada, financial.Frozen, "1005", "0", "400")
	wantErr(t, x.changeState("maker", ada, "unfreeze"), store.ErrConflict)
	x.decideChange(ada, financial.Approved)
	x.wantAccount(ada, financial.Active, "1005", "605", "400")

	// Closed only when it is empty and nothing waits, and for good.
	wantErr(t, x.changeState("maker", ada, "close"), store.ErrAccountNotEmpty)
	if _, e = x.f.DecideMove(ctx, x.As("checker"), waiting.ID, financial.Approved, "ok"); e != nil {
		t.Fatal(e)
	}
	if _, e = x.move(identity.KeyRole, "transfer", ada, bola, 605, "NGN"); e != nil {
		t.Fatal(e)
	}
	if e = x.changeState(identity.KeyRole, ada, "close"); e != nil {
		t.Fatal(e)
	}
	x.wantAccount(ada, financial.Closed, "0", "0", "0")
	_, e = x.move(identity.KeyRole, "transfer", bola, ada, 1, "NGN")
	wantErr(t, e, store.ErrAccountClosed)
	_, e = x.move("sandbox_operator", "funding", bank, ada, 1, "NGN")
	wantErr(t, e, store.ErrAccountClosed)
	for _, kind := range []string{"freeze", "unfreeze", "close"} {
		wantErr(t, x.changeState("owner", ada, kind), store.ErrAccountState)
	}
	list, total, e := x.f.AccountChanges(ctx, x.As("auditor"), ada, "", 10, 0)
	if e != nil || total != 4 || list[0].Kind != "close" || list[3].Kind != "open" {
		t.Fatalf("%+v %v", list, e)
	}
	wantErr(t, x.changeState(identity.KeyRole, bank, "freeze"), store.ErrForbidden)
}

// Customers' money never pays for the company, and the other way round.
func TestCustomerAndCompanyMoneyStayApart(t *testing.T) {
	x := setup(t)
	pool, own := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Settlement, "NGN", "company")
	ada, agent := x.account(financial.Personal, "NGN", ""), x.account(financial.Agent, "NGN", "")
	buffer, reserve := x.account(financial.Treasury, "NGN", ""), x.account(financial.Treasury, "NGN", "")
	x.arrive(pool, ada, 700, "NGN")
	m, e := x.move("sandbox_operator", "funding", own, buffer, 900, "NGN")
	if e != nil || m.State != financial.ApprovalPending { // also money that arrives for the company
		t.Fatalf("%+v %v", m, e)
	}
	if _, e = x.f.DecideMove(ctx, x.As("checker"), m.ID, financial.Approved, "ok"); e != nil {
		t.Fatal(e)
	}
	for _, c := range [][3]string{{"transfer", ada, buffer}, {"transfer", buffer, ada}, {"funding", pool, buffer}, {"funding", own, ada}, {"transfer", pool, ada}, {"transfer", ada, pool}, {"funding", ada, agent}, {"funding", pool, own}} {
		_, e = x.move("owner", c[0], c[1], c[2], 1, "NGN")
		wantErr(t, e, store.ErrDoNotMix)
	}
	_, e = x.move(identity.KeyRole, "transfer", buffer, reserve, 1, "NGN")
	wantErr(t, e, store.ErrForbidden)
	if m, e = x.move("maker", "transfer", buffer, reserve, 200, "NGN"); e != nil || m.State != financial.ApprovalPending {
		t.Fatalf("%+v %v", m, e)
	}
	if _, e = x.f.DecideMove(ctx, x.As("checker"), m.ID, financial.Approved, "ok"); e != nil {
		t.Fatal(e)
	}
	if _, e = x.move(identity.KeyRole, "transfer", ada, agent, 300, "NGN"); e != nil {
		t.Fatal(e)
	}
	x.wantPositions("NGN customer 700/700 0;NGN company 900/900 0;")
}

// The test currency has three decimals. It is there to prove that no amount of one currency becomes one of another.
func TestCurrenciesNeverMix(t *testing.T) {
	x := setup(t)
	list, e := x.f.Currencies(ctx, x.As("auditor"))
	if e != nil || len(list) < 3 || list[0] != (financial.Currency{Code: "NGN", Name: "Nigerian naira", Decimals: 2, State: "approved"}) || list[1].Code != "XTS" || list[1].Decimals != 3 {
		t.Fatalf("%+v %v", list, e)
	}
	for _, code := range []string{"USD", "ZZZ"} { // known but not approved, and unknown
		_, e = x.askAccount("maker", financial.Personal, code, "")
		wantErr(t, e, store.ErrCurrency)
	}
	bank, test := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Settlement, "XTS", "customer")
	ada, coins, more := x.account(financial.Personal, "NGN", ""), x.account(financial.Personal, "XTS", ""), x.account(financial.Personal, "XTS", "")
	x.arrive(bank, ada, 1000, "NGN")
	x.arrive(test, coins, 2000, "XTS")
	for _, c := range [][3]string{{ada, coins, "NGN"}, {ada, coins, "XTS"}, {coins, more, "NGN"}} {
		_, e = x.move(identity.KeyRole, "transfer", c[0], c[1], 1, c[2])
		wantErr(t, e, store.ErrDoNotMix)
	}
	_, e = x.move("sandbox_operator", "funding", bank, coins, 1, "NGN")
	wantErr(t, e, store.ErrDoNotMix)
	moved, e := x.move(identity.KeyRole, "transfer", coins, more, 500, "XTS")
	if e != nil {
		t.Fatal(e)
	}
	x.wantPositions("NGN customer 1000/1000 0;XTS customer 2000/2000 0;")
	// A correction keeps the currency of what it corrects.
	x.change("maker", financial.Reversal, *moved.EntryID, 0)
	x.wantAccount(coins, financial.Active, "2000", "2000", "0")
	x.wantAccount(more, financial.Active, "0", "0", "0")
	// Payments, payouts and settlements stay in naira, and the shop's balance counts naira only.
	pay := intent("payment")
	pay.Currency = "XTS"
	if _, _, e = x.f.Create(ctx, x.As("maker"), pay, testdb.Key()); e == nil {
		t.Fatal("a payment in another currency was accepted")
	}
	x.wantMoney("0", "0", "0")
	sums := map[string]string{}
	books, _ := x.f.LedgerAccounts(ctx, x.As("auditor"))
	for _, a := range books {
		if a.ID != nil || a.Class == "" {
			t.Fatalf("%+v", a)
		}
		sums[a.Code+a.Currency] = a.Balance
	}
	if fmt.Sprint(sums) != fmt.Sprint(map[string]string{"SIM_PERSONAL_ACCOUNTNGN": "1000", "SIM_PERSONAL_ACCOUNTXTS": "2000", "SIM_SETTLEMENT_ACCOUNTNGN": "1000", "SIM_SETTLEMENT_ACCOUNTXTS": "2000"}) {
		t.Fatal(sums)
	}
}

// Whoever writes to the database directly is stopped as well.
func TestTheDatabaseProtectsAccounts(t *testing.T) {
	x := setup(t)
	bank, ada, buffer, coins := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Personal, "NGN", ""), x.account(financial.Treasury, "NGN", ""), x.account(financial.Personal, "XTS", "")
	x.arrive(bank, ada, 1000, "NGN")
	const account = "insert into cufs.financial_accounts(tenant_id,mode,type,currency,name,created_by,state) values($1,'sandbox','personal',$2,'x','x',$3)"
	const change = "insert into cufs.account_changes(tenant_id,mode,account_id,kind,reason,maker,request_key,request_hash,state,decided_at) values($1,'sandbox',$2,$3,'x','x',$4,repeat('0',64),$5,case when $5='approved' then now() end)"
	const move = "insert into cufs.account_moves(tenant_id,mode,kind,from_account,to_account,amount_minor,currency,reason,by_app,maker,request_key,request_hash,state,decided_at) values($1,'sandbox','transfer',$2,$3,1,$4,'x',$5,'x',$6,repeat('0',64),$7,case when $7='succeeded' then now() end)"
	for name, c := range map[string]struct {
		code string
		q    string
		args []any
	}{
		"open without a reason":           {raised, account, []any{x.ID, "NGN", "approval_pending"}},
		"active from the start":           {raised, account, []any{x.ID, "NGN", "active"}},
		"a currency without approval":     {raised, account, []any{x.ID, "USD", "approval_pending"}},
		"close without a reason":          {raised, "update cufs.financial_accounts set state='closed' where tenant_id=$1 and id=$2", []any{x.ID, coins}},
		"another owner":                   {denied, "update cufs.financial_accounts set name='x' where tenant_id=$1 and id=$2", []any{x.ID, ada}},
		"an account that disappears":      {denied, "delete from cufs.financial_accounts where tenant_id=$1 and id=$2", []any{x.ID, coins}},
		"a change that is not made":       {raised, change, []any{x.ID, ada, "freeze", testdb.Key(), "approved"}},
		"treasury closed by one person":   {raised, change, []any{x.ID, buffer, "close", testdb.Key(), "approved"}},
		"customer money for the company":  {raised, move, []any{x.ID, ada, buffer, "NGN", false, testdb.Key(), "approval_pending"}},
		"another currency":                {"23503", move, []any{x.ID, ada, coins, "NGN", true, testdb.Key(), "succeeded"}},
		"a person alone":                  {raised, move, []any{x.ID, ada, buffer, "NGN", false, testdb.Key(), "succeeded"}},
		"a move that is not in the books": {raised, move, []any{x.ID, ada, x.account(financial.Agent, "NGN", ""), "NGN", true, testdb.Key(), "succeeded"}},
		"other decimals":                  {denied, "update cufs.currencies set decimals=0 where code=$1", []any{"NGN"}},
	} {
		if e := x.exec(x.api, c.q, c.args...); testdb.Code(e) != c.code {
			t.Errorf("%s: %v", name, e)
		}
	}
	wantCode(t, x.exec(x.migrator, "update cufs.currencies set decimals=0 where code=$1", "NGN"), raised)

	// Not even the approved path can post another amount than was asked for, or take more than is there.
	ledger := func(tx pgx.Tx, account string) (id string) {
		if e := tx.QueryRow(ctx, "select id::text from cufs.ledger_accounts where tenant_id=$1 and account_id=$2", x.ID, account).Scan(&id); e != nil {
			t.Fatal(e)
		}
		return
	}
	agent := x.account(financial.Agent, "NGN", "")
	for asked, posted := range map[int]int{1: 2, 1001: 1001} {
		e := store.Scoped(ctx, x.api, x.ID, func(tx pgx.Tx) error {
			var id, posting string
			if e := tx.QueryRow(ctx, "insert into cufs.account_moves(tenant_id,mode,kind,from_account,to_account,amount_minor,currency,reason,by_app,maker,request_key,request_hash,state,decided_at) values($1,'sandbox','transfer',$2,$3,$4,'NGN','x',true,'x',$5,repeat('0',64),'succeeded',now()) returning id::text",
				x.ID, ada, agent, asked, testdb.Key()).Scan(&id); e != nil {
				t.Fatal(e)
			}
			if e := tx.QueryRow(ctx, "insert into cufs.postings(tenant_id,mode,kind,currency,move_id,created_by) values($1,'sandbox','account_transfer','NGN',$2,'x') returning id::text", x.ID, id).Scan(&posting); e != nil {
				t.Fatal(e)
			}
			for i, l := range [][2]string{{ledger(tx, ada), "debit"}, {ledger(tx, agent), "credit"}} {
				if _, e := tx.Exec(ctx, "insert into cufs.posting_lines(tenant_id,mode,posting_id,line,account_id,side,amount_minor,currency) values($1,'sandbox',$2,$3,$4,$5,$6,'NGN')", x.ID, posting, i+1, l[0], l[1], posted); e != nil {
					t.Fatal(e)
				}
			}
			return nil
		})
		wantCode(t, e, raised)
	}
	x.wantAccount(ada, financial.Active, "1000", "1000", "0")
	x.wantAccount(agent, financial.Active, "0", "0", "0")
}

// A difference between the money that is held and the money that is owed cannot arise through any door. If it is there all the
// same, for example after a repair by hand, no period is closed.
func TestADifferenceStopsTheClosing(t *testing.T) {
	x := setup(t)
	x.fund(700)
	bank, ada := x.account(financial.Settlement, "NGN", "customer"), x.account(financial.Personal, "NGN", "")
	x.arrive(bank, ada, 1000, "NGN")
	day := time.Now().UTC().Add(time.Hour).AddDate(0, 0, -7).Format(time.DateOnly)
	tx, e := x.migrator.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if e = store.Scope(ctx, tx, x.ID); e != nil {
		t.Fatal(e)
	}
	for _, q := range []string{"alter table cufs.posting_lines disable trigger user", "update cufs.posting_lines set amount_minor=999 where side='credit'"} {
		if _, e = tx.Exec(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	_, e = tx.Exec(ctx, "select cufs.close_period($1::text::date,'x')", day)
	wantCode(t, e, raised)
	tx.Rollback(ctx)
	if _, e = x.f.ClosePeriod(ctx, x.As("owner"), day); e != nil {
		t.Fatal(e)
	}
}
