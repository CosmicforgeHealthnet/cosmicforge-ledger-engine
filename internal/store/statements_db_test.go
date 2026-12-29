package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// sample gives what the test bank would send.
func (x fixture) sample() financial.BankStatement {
	x.t.Helper()
	s, e := x.f.SampleBankStatement(ctx, x.As("sandbox_operator"))
	if e != nil {
		x.t.Fatal(e)
	}
	return s
}

// imports keeps a statement, after its balance was made to fit its lines.
func (x fixture) imports(s financial.BankStatement) store.BankStatement {
	x.t.Helper()
	s.ClosingMinor = s.OpeningMinor
	for _, l := range s.Lines {
		s.ClosingMinor += l.AmountMinor
	}
	out, _, e := x.f.ImportBankStatement(ctx, x.As("sandbox_operator"), s, testdb.Key())
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}

// compares gives the differences, and checks that they explain exactly why the balances are not the same.
func (x fixture) compares(kinds ...string) store.BankComparison {
	x.t.Helper()
	out, e := x.f.CompareBank(ctx, x.As("auditor"), 100, 0)
	if e != nil {
		x.t.Fatal(e)
	}
	number := func(v string) (n int64) {
		for _, c := range v {
			if c != '-' {
				n = n*10 + int64(c-'0')
			}
		}
		if v[0] == '-' {
			return -n
		}
		return n
	}
	sum, got := number(out.Opening), map[string]int{}
	for _, d := range out.Items {
		sum += d.Difference
		got[d.Kind]++
	}
	for _, k := range kinds {
		got[k]--
	}
	for k, n := range got {
		if n != 0 {
			x.t.Fatalf("%s: %+v", k, out.Items)
		}
	}
	if sum != number(out.Bank)-number(out.Ledger) || out.Total != len(out.Items) {
		x.t.Fatalf("bank %s, ledger %s, explained %d: %+v", out.Bank, out.Ledger, sum, out.Items)
	}
	return out
}
func (x fixture) reference(payment string) string {
	x.t.Helper()
	i, e := x.f.Get(ctx, x.As("owner"), payment)
	if e != nil {
		x.t.Fatal(e)
	}
	return i.Reference
}

func TestAStatementMatchesTheLedger(t *testing.T) {
	x := setup(t).later()
	x.bank("4821")
	x.compares() // no statement, no differences
	pay := x.paid()
	x.fund(1000)
	refund, e := x.refund(pay.ID, 4000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	testdb.Execute(t, x.ID, refund.ID)
	paid, e := x.pays(x.As("owner"), "982000")
	if e != nil {
		t.Fatal(e)
	}
	d := x.disputed(700)
	if _, e = x.f.AcceptDispute(ctx, x.As("owner"), d.ID); e != nil {
		t.Fatal(e)
	}
	s := x.sample()
	if len(s.Lines) != 6 || s.OpeningMinor != 0 { // three payments, a refund, a settlement and a dispute; fees stay inside
		t.Fatalf("%+v", s)
	}
	made := x.imports(s)
	if made.Matched != 6 || made.Lines != 6 {
		t.Fatalf("%+v", made)
	}
	if c := x.compares(); c.Bank != c.Ledger || c.Until == nil || *c.Until != s.To {
		t.Fatalf("%+v", c)
	}
	if got, _ := x.f.Settlement(ctx, x.As("owner"), paid.ID); got.State != "reconciled" || got.MatchedAt == nil {
		t.Fatalf("%+v", got)
	}
	lines, total, e := x.f.BankLines(ctx, x.As("auditor"), made.ID, 10, 0)
	if e != nil || total != 6 || len(lines) != 6 {
		t.Fatal(lines, e)
	}
	for _, l := range lines {
		if len(l.EntryIDs) != 1 || *l.How != "reference" {
			t.Fatalf("%+v", l)
		}
	}
	_, e = x.f.SampleBankStatement(ctx, x.As("owner"))
	wantErr(t, e, store.ErrNoNewDays)
}

func TestStatementsFollowEachOther(t *testing.T) {
	x := setup(t)
	x.fund(1000)
	s, operator := x.sample(), x.As("sandbox_operator")
	early, late := s, s
	split := time.Now().AddDate(0, 0, -5).Format(time.DateOnly)
	early.To = split
	key := testdb.Key()
	first, replay, e := x.f.ImportBankStatement(ctx, operator, early, key)
	if e != nil || replay {
		t.Fatal(e)
	}
	again, replay, e := x.f.ImportBankStatement(ctx, operator, early, key)
	if e != nil || !replay || again.ID != first.ID {
		t.Fatal(again, e)
	}
	late.From, late.OpeningMinor, late.ClosingMinor, late.Lines = split, 1000, 1000, nil
	_, _, e = x.f.ImportBankStatement(ctx, operator, late, key)
	wantErr(t, e, store.ErrConflict)
	_, _, e = x.f.ImportBankStatement(ctx, operator, late, testdb.Key()) // a day twice
	wantErr(t, e, store.ErrStatementFollows)
	late.From = time.Now().AddDate(0, 0, -4).Format(time.DateOnly)
	late.OpeningMinor, late.ClosingMinor = 999, 999
	_, _, e = x.f.ImportBankStatement(ctx, operator, late, testdb.Key()) // another balance
	wantErr(t, e, store.ErrStatementFollows)
	late.OpeningMinor, late.ClosingMinor = 1000, 1000
	late.To = time.Now().AddDate(0, 0, 1).Format(time.DateOnly)
	_, _, e = x.f.ImportBankStatement(ctx, operator, late, testdb.Key())
	wantErr(t, e, store.ErrDayNotOver)
	late.To = s.To
	_, _, e = x.f.ImportBankStatement(ctx, x.As("maker"), late, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	// Many at the same time: one wins, and the others see that these days are there.
	won := 0
	for _, e := range race(func(int) error { _, _, e := x.f.ImportBankStatement(ctx, operator, late, testdb.Key()); return e }) {
		if e == nil {
			won++
		} else {
			wantErr(t, e, store.ErrStatementFollows)
		}
	}
	if list, total, e := x.f.BankStatements(ctx, x.As("auditor"), 10, 0); won != 1 || e != nil || total != 2 || list[1].ID != first.ID {
		t.Fatal(won, list, e)
	}
	x.compares()
}

func TestEveryDifferenceIsListed(t *testing.T) {
	x := setup(t)
	good, other, missing := x.fund(1000), x.fund(2000), x.fund(3000)
	s := x.sample()
	day := s.Lines[0].Day
	s.OpeningMinor = 50 // from before
	s.Lines = []financial.BankLine{
		{Day: day, AmountMinor: 1000, Reference: x.reference(good)},
		{Day: day, AmountMinor: 1000, Reference: x.reference(good)},  // twice
		{Day: day, AmountMinor: 1990, Reference: x.reference(other)}, // ten kobo short
		{Day: day, AmountMinor: 77, Reference: "UNKNOWN"},
		{Day: day, AmountMinor: -25, Description: "Account charge"},
	}
	made := x.imports(s)
	if made.Matched != 1 {
		t.Fatalf("%+v", made)
	}
	c := x.compares("seen_twice", "wrong_amount", "not_in_ledger", "not_in_ledger", "not_at_bank")
	if c.Bank != "4092" || c.Ledger != "6000" || c.Opening != "50" {
		t.Fatalf("%+v", c)
	}
	for _, d := range c.Items {
		if d.Kind == "wrong_amount" && (*d.Bank != 1990 || *d.Ledger != 2000 || d.Difference != -10) || d.Kind == "not_at_bank" && (d.Reference != x.reference(missing) || *d.Ledger != 3000 || d.Line != nil) {
			t.Fatalf("%+v", d)
		}
	}
	// The next statement brings the payment that was late.
	next := financial.BankStatement{From: x.day(0), To: x.day(0), OpeningMinor: 4092, Lines: []financial.BankLine{{Day: x.day(0), AmountMinor: 3000, Reference: x.reference(missing)}}}
	x = x.later()
	x.imports(next)
	x.compares("seen_twice", "wrong_amount", "not_in_ledger", "not_in_ledger")
}
func (x fixture) day(ago int) string {
	return time.Now().In(time.FixedZone("WAT", 3600)).AddDate(0, 0, -ago).Format(time.DateOnly)
}

func TestACorrectionNeedsApproval(t *testing.T) {
	x := setup(t)
	pay := x.fund(2000)
	s := x.sample()
	day := s.Lines[0].Day
	s.Lines = []financial.BankLine{{Day: day, AmountMinor: 1990, Reference: x.reference(pay)}, {Day: day, AmountMinor: 77, Reference: "UNKNOWN"}}
	made := x.imports(s)
	entry := *x.compares("wrong_amount", "not_in_ledger").Items[0].EntryID
	owner := x.As("owner")
	correct := func(line int, kind string, entries ...string) (store.LedgerRequest, error) {
		out, _, e := x.f.CorrectBankLine(ctx, x.As("sandbox_operator"), made.ID, line, financial.LineMatch{Kind: kind, EntryIDs: entries, Reason: "Seen on the statement"}, testdb.Key())
		return out, e
	}
	_, _, e := x.f.CorrectBankLine(ctx, x.As("maker"), made.ID, 1, financial.LineMatch{Kind: "provider_fee", EntryIDs: []string{entry}, Reason: "x"}, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	_, e = correct(1, "money_found", entry) // the bank has less, not more
	wantErr(t, e, store.ErrCorrectionTheOther)
	_, e = correct(9, "provider_fee", entry)
	wantErr(t, e, store.ErrNotFound)
	_, e = correct(1, "provider_fee", made.ID)
	wantErr(t, e, store.ErrNotFound)
	wantErr(t, x.f.MatchBankLine(ctx, owner, made.ID, 1, financial.LineMatch{EntryIDs: []string{entry}, Reason: "x"}), store.ErrDifferentAmount)

	q, e := correct(1, "provider_fee", entry)
	if e != nil || q.Amount != 10 || q.State != "approval_pending" || *q.StatementID != made.ID || *q.Line != 1 {
		t.Fatalf("%+v %v", q, e)
	}
	_, e = correct(1, "provider_fee", entry)
	wantErr(t, e, store.ErrLineWaiting)
	if c := x.compares("wrong_amount", "not_in_ledger"); c.Items[0].RequestID == nil || *c.Items[0].RequestID != q.ID { // nothing changes yet
		t.Fatalf("%+v", c.Items)
	}
	_, e = x.f.DecideLedgerChange(ctx, x.As("sandbox_operator"), q.ID, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	if _, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "rejected", "Ask the bank"); e != nil {
		t.Fatal(e)
	}
	x.compares("wrong_amount", "not_in_ledger")
	if q, e = correct(1, "provider_fee", entry); e != nil {
		t.Fatal(e)
	}
	if q, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "approved", "ok"); e != nil || q.PostingID == nil {
		t.Fatal(e)
	}
	x.compares("not_in_ledger")
	if q, e = correct(2, "money_found"); e != nil || q.Amount != 77 {
		t.Fatal(q, e)
	}
	if _, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	if c := x.compares(); c.Bank != "2067" || c.Ledger != "2067" {
		t.Fatalf("%+v", c)
	}
	_, e = correct(2, "money_found")
	wantErr(t, e, store.ErrLineMatched)
	x.wantMoney("2000", "2000", "0") // what the shop has did not change
	lines, _, e := x.f.BankLines(ctx, owner, made.ID, 10, 0)
	if e != nil || len(lines[0].EntryIDs) != 2 || *lines[0].How != "correction" || len(lines[1].EntryIDs) != 1 {
		t.Fatalf("%+v %v", lines, e)
	}
}

func TestAPersonMatchesALine(t *testing.T) {
	x := setup(t)
	x.fund(1000)
	x.fund(500)
	s := x.sample()
	day := s.Lines[0].Day
	s.Lines = []financial.BankLine{{Day: day, AmountMinor: 1500, Description: "Both payments at once"}, {Day: day, AmountMinor: 500, Description: "Something else"}}
	made := x.imports(s)
	var entries []string
	for _, d := range x.compares("not_in_ledger", "not_in_ledger", "not_at_bank", "not_at_bank").Items {
		if d.EntryID != nil {
			entries = append(entries, *d.EntryID)
		}
	}
	match := financial.LineMatch{EntryIDs: entries, Reason: "The bank adds them up"}
	wantErr(t, x.f.MatchBankLine(ctx, x.As("checker"), made.ID, 1, match), store.ErrForbidden)
	won := 0
	for _, e := range race(func(int) error { return x.f.MatchBankLine(ctx, x.As("owner"), made.ID, 1, match) }) {
		if e == nil {
			won++
		} else {
			wantErr(t, e, store.ErrLineMatched)
		}
	}
	if won != 1 {
		t.Fatal(won)
	}
	x.compares("not_in_ledger")
	wantErr(t, x.f.MatchBankLine(ctx, x.As("owner"), made.ID, 2, financial.LineMatch{EntryIDs: entries[:1], Reason: "x"}), store.ErrLineMatched) // an entry counts once
	other := testdb.NewTenant(t, x.migrator)
	wantErr(t, x.f.MatchBankLine(ctx, other.As("owner"), made.ID, 2, match), store.ErrNotFound)
}

func TestAnEntryAndItsReversalCancelEachOther(t *testing.T) {
	x := setup(t).later()
	pay := x.paid()
	refund, e := x.refund(pay.ID, 4000)
	if e != nil {
		t.Fatal(e)
	}
	x.decide(refund.ID, "approved")
	testdb.Execute(t, x.ID, refund.ID)
	s := x.sample()
	s.Lines = s.Lines[:1] // the refund never left the bank
	if s.Lines[0].AmountMinor < 0 {
		t.Fatalf("%+v", s)
	}
	x.imports(s)
	entry := *x.compares("not_at_bank").Items[0].EntryID
	q, e := x.ask("sandbox_operator", "reversal", entry, 0)
	if e != nil {
		t.Fatal(e)
	}
	if c := x.compares("not_at_bank"); c.Items[0].RequestID == nil || *c.Items[0].RequestID != q.ID {
		t.Fatalf("%+v", c.Items)
	}
	if _, e = x.f.DecideLedgerChange(ctx, x.As("checker"), q.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	x.compares()
	// But when the bank shows that it left after all, it must show it coming back too.
	next := financial.BankStatement{From: nextDay(s.To), To: nextDay(s.To), OpeningMinor: s.Lines[0].AmountMinor}
	next.Lines = []financial.BankLine{{Day: next.From, AmountMinor: -4000, Reference: "sim-" + refund.ID}}
	x.f.Now = func() time.Time { return time.Now().AddDate(0, 0, 12) }
	x.imports(next)
	if c := x.compares("not_at_bank"); *c.Items[0].EntryKind != "reversal" || *c.Items[0].Ledger != 4000 {
		t.Fatalf("%+v", c.Items)
	}
}
func nextDay(v string) string {
	d, _ := time.Parse(time.DateOnly, v)
	return d.AddDate(0, 0, 1).Format(time.DateOnly)
}

func TestTheDatabaseProtectsStatements(t *testing.T) {
	x := setup(t)
	x.fund(1000)
	x.fund(300)
	s := x.sample()
	s.Lines[1].Reference = "OTHER"
	made := x.imports(s)
	var free string
	for _, d := range x.compares("not_in_ledger", "not_at_bank").Items {
		if d.EntryID != nil {
			free = *d.EntryID
		}
	}
	head := "insert into cufs.bank_statements(tenant_id,mode,from_day,to_day,opening_minor,closing_minor,lines,imported_by,request_key,request_hash) values($1,'sandbox',$2,$2,$3,$4,$5,'x','123456789012',repeat('a',64))"
	link := "insert into cufs.bank_matches(tenant_id,mode,entry_id,statement_id,line,how,reason,matched_by) values($1,'sandbox',$2,$3,$4,$5,$6,'x')"
	today := nextDay(s.To)
	wantCode(t, x.exec(x.api, head, x.ID, nextDay(today), 1300, 1300, 0), raised) // a day left out
	wantCode(t, x.exec(x.api, head, x.ID, today, 1, 1, 0), raised)                // another balance
	wantCode(t, x.exec(x.api, head, x.ID, today, 1300, 1301, 0), raised)          // does not add up
	wantCode(t, x.exec(x.api, head, x.ID, today, 1300, 1300, 1), raised)          // a line is missing
	wantCode(t, x.exec(x.api, "insert into cufs.bank_lines(tenant_id,mode,statement_id,line,day,amount_minor,reference,description) values($1,'sandbox',$2,3,$3,5,'','')", x.ID, made.ID, s.To), raised)
	wantCode(t, x.exec(x.api, link, x.ID, free, made.ID, 1, "person", "x"), raised) // the line has its entry already
	wantCode(t, x.exec(x.api, link, x.ID, free, made.ID, 2, "person", nil), "23514")
	wantCode(t, x.exec(x.api, link, x.ID, free, made.ID, 2, "correction", "x"), raised) // nobody approved
	wantCode(t, x.exec(x.api, link, x.ID, made.ID, made.ID, 2, "person", "x"), raised)  // no such entry
	for _, table := range []string{"bank_statements", "bank_lines", "bank_matches"} {
		wantCode(t, x.exec(x.migrator, "delete from cufs."+table), raised)
		wantCode(t, x.exec(x.migrator, "update cufs."+table+" set mode=mode"), raised)
		wantCode(t, x.exec(x.api, "delete from cufs."+table), denied)
		wantCode(t, x.exec(testdb.Worker(t), "select 1 from cufs."+table), denied)
	}
	if e := x.exec(x.api, link, x.ID, free, made.ID, 2, "person", "x"); e != nil {
		t.Fatal(e)
	}
}

// The longest statement, once with everything right and once with every amount wrong: neither may come near the time limit of a query.
func TestTheLongestStatement(t *testing.T) {
	for name, off := range map[string]int64{"right": 0, "wrong": 1} {
		t.Run(name, func(t *testing.T) {
			x := setup(t)
			x.fund(1)
			if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
				_, e := tx.Exec(ctx, `with n as (select gen_random_uuid() as id,i from generate_series(1,999) i),
     made as (insert into cufs.intents(id,tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,created_at,updated_at) select id,$1,'sandbox','payment',1000+i,'NGN','MANY-'||i,'sandbox_confirmed','fund',now()-interval '10 days',now()-interval '10 days' from n)
    insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,created_at) select $1,'sandbox',n.id,d.id,c.id,1000+n.i,'NGN','sandbox_simulation',now()-interval '10 days'
     from n,cufs.ledger_accounts d,cufs.ledger_accounts c where d.tenant_id=$1 and c.tenant_id=$1 and d.code='SIM_CLEARING' and c.code='SIM_MERCHANT_PAYABLE'`, x.ID)
				return e
			}); e != nil {
				t.Fatal(e)
			}
			s := x.sample()
			for i := range s.Lines {
				s.Lines[i].AmountMinor += off
			}
			start := time.Now()
			made := x.imports(s)
			took := time.Since(start)
			c, e := x.f.CompareBank(ctx, x.As("auditor"), 100, 900)
			if e != nil || made.Lines != 1000 || made.Matched != 1000*int(1-off) || c.Total != 1000*int(off) {
				t.Fatalf("%+v %d %v", made, c.Total, e)
			}
			t.Log(took, time.Since(start)-took)
			if time.Since(start) > 8*time.Second {
				t.Fatal("too slow")
			}
		})
	}
}
