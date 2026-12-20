package store_test

import (
	"fmt"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func (x fixture) askBank(last4 string) store.BankRequest {
	x.t.Helper()
	out, e := x.f.AddBankAccount(ctx, x.As("maker"), "Example Bank", "Example Retail Ltd", last4)
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}
func (x fixture) bank(last4 string) string {
	x.t.Helper()
	out, e := x.f.DecideBank(ctx, x.As("checker"), x.askBank(last4).ID, "approved", "ok")
	if e != nil {
		x.t.Fatal(e)
	}
	return out.AccountID
}
func (x fixture) banking() store.Banking {
	x.t.Helper()
	out, e := x.f.Banking(ctx, x.As("auditor"))
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}

func TestABankAccountNeedsApproval(t *testing.T) {
	x := setup(t)
	asked := x.askBank("4821")
	if asked.State != "in_review" || asked.Kind != "add" || asked.Bank != "Example Bank" || asked.Last4 != "4821" || asked.CreatedBy != store.Actor(x.As("maker")) || asked.DecidedAt != nil {
		t.Fatalf("%+v", asked)
	}
	if b := x.banking(); len(b.Accounts) != 1 || b.Accounts[0].Default || b.Accounts[0].State != "in_review" || b.Accounts[0].Holder != "Example Retail Ltd" || len(b.Requests) != 1 {
		t.Fatalf("%+v", b)
	}
	// Not yet approved, so it cannot become the default either.
	_, e := x.f.RequestDefault(ctx, x.As("maker"), asked.AccountID)
	wantErr(t, e, store.ErrConflict)
	_, e = x.f.AddBankAccount(ctx, x.As("owner"), "EXAMPLE bank", "Somebody Else", "4821")
	wantErr(t, e, store.ErrBankAccountExists)

	// The first approved account receives the settlements; a second one only when that is approved too.
	done, e := x.f.DecideBank(ctx, x.As("checker"), asked.ID, "approved", "checked")
	if e != nil || done.State != "approved" || done.Reason != "checked" || done.DecidedAt == nil {
		t.Fatal(done, e)
	}
	if _, e = x.f.DecideBank(ctx, x.As("checker"), asked.ID, "approved", "checked"); e != nil {
		t.Fatal("the same answer again", e)
	}
	_, e = x.f.DecideBank(ctx, x.As("owner"), asked.ID, "rejected", "no")
	wantErr(t, e, store.ErrConflict)
	second := x.bank("7395")
	if b := x.banking(); len(b.Accounts) != 2 || !b.Accounts[0].Default || b.Accounts[0].Last4 != "4821" || b.Accounts[1].Default || b.Accounts[1].DecidedAt == nil {
		t.Fatalf("%+v", b)
	}
	_, e = x.f.RequestDefault(ctx, x.As("maker"), asked.AccountID)
	wantErr(t, e, store.ErrConflict)
	change, e := x.f.RequestDefault(ctx, x.As("maker"), second)
	if e != nil || change.Kind != "default" {
		t.Fatal(change, e)
	}
	_, e = x.f.RequestDefault(ctx, x.As("owner"), second)
	wantErr(t, e, store.ErrBankRequestOpen)
	if b := x.banking(); b.Accounts[0].Last4 != "4821" || b.Requests[0].ID != change.ID {
		t.Fatalf("%+v", b)
	}
	if _, e = x.f.DecideBank(ctx, x.As("checker"), change.ID, "rejected", "not now"); e != nil || x.banking().Accounts[0].Last4 != "4821" {
		t.Fatal(e)
	}
	if change, e = x.f.RequestDefault(ctx, x.As("maker"), second); e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.DecideBank(ctx, x.As("owner"), change.ID, "approved", "yes"); e != nil {
		t.Fatal(e)
	}
	if b := x.banking(); b.Accounts[0].Last4 != "7395" || b.Accounts[1].Default {
		t.Fatalf("%+v", b)
	}
	// One event for each request and each decision, and none for the repeated one.
	x.wantCounts(map[string]int{"outbox": 8, "audit_events": 8})
}

func TestARejectedBankAccountIsGoneAndCanBeAskedAgain(t *testing.T) {
	x := setup(t)
	if _, e := x.f.DecideBank(ctx, x.As("checker"), x.askBank("4821").ID, "rejected", "wrong name"); e != nil {
		t.Fatal(e)
	}
	if b := x.banking(); len(b.Accounts) != 0 || len(b.Requests) != 1 || b.Requests[0].Reason != "wrong name" {
		t.Fatalf("%+v", b)
	}
	x.bank("4821")
}

func TestWhoDecidesOnBankAccounts(t *testing.T) {
	x := setup(t)
	asked := x.askBank("0001")
	maker := x.As("maker")
	maker.Role = "checker" // the same person with another role
	_, e := x.f.DecideBank(ctx, maker, asked.ID, "approved", "mine")
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.DecideBank(ctx, x.As("maker"), asked.ID, "approved", "mine")
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.AddBankAccount(ctx, x.As("checker"), "Example Bank", "Ltd", "0002")
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.Banking(ctx, x.As("unknown"))
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.DecideBank(ctx, x.As("checker"), asked.ID, "in_review", "x")
	wantErr(t, e, store.ErrConflict)
	// An owner may do both.
	own, e := x.f.AddBankAccount(ctx, x.As("owner"), "Example Bank", "Ltd", "0003")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = x.f.DecideBank(ctx, x.As("owner"), own.ID, "approved", "mine"); e != nil {
		t.Fatal(e)
	}
	// Another shop sees and changes nothing.
	other := fixture{t, x.api, x.migrator, x.f, testdb.NewTenant(t, x.migrator)}
	if b := other.banking(); len(b.Accounts) != 0 || len(b.Requests) != 0 {
		t.Fatalf("%+v", b)
	}
	_, e = x.f.DecideBank(ctx, other.As("owner"), asked.ID, "approved", "x")
	wantErr(t, e, store.ErrNotFound)
	_, e = x.f.RequestDefault(ctx, other.As("owner"), own.AccountID)
	wantErr(t, e, store.ErrNotFound)
}

func TestBankAccountsAreLimited(t *testing.T) {
	x := setup(t)
	for i := range store.MaxBankAccounts {
		x.askBank(fmt.Sprintf("%04d", i))
	}
	_, e := x.f.AddBankAccount(ctx, x.As("maker"), "Example Bank", "Ltd", "9999")
	wantErr(t, e, store.ErrTooManyBankAccounts)
}

func TestApprovingAtTheSameTimeGivesOneDefault(t *testing.T) {
	x := setup(t)
	var ids [parallel]string
	for i := range ids {
		ids[i] = x.askBank(fmt.Sprintf("%04d", i)).ID
	}
	for _, e := range race(func(i int) error {
		_, e := x.f.DecideBank(ctx, x.As("checker"), ids[i], "approved", "ok")
		return e
	}) {
		if e != nil {
			t.Fatal(e)
		}
	}
	defaults := 0
	for _, a := range x.banking().Accounts {
		if a.Default {
			defaults++
		}
	}
	if defaults != 1 {
		t.Fatal(defaults)
	}
}

// The database must refuse to move the shop's money elsewhere, whatever the program does.
func TestTheDatabaseProtectsBankAccounts(t *testing.T) {
	x := setup(t)
	first, second, waiting := x.bank("0001"), x.bank("0002"), x.askBank("0003")
	const decide = "update cufs.bank_requests set state='approved',checker='c',reason='r',decided_at=now() where id=$1"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"update cufs.bank_accounts set state='approved' where id=$1", []any{waiting.AccountID}}, // no approval
		{"update cufs.bank_accounts set is_default=false where id=$1", []any{first}},
		{decide, []any{waiting.ID}}, // approved, but not carried out
		{"insert into cufs.bank_accounts(tenant_id,mode,bank,holder,last4) values($1,'sandbox','Bank','Ltd','0009')", []any{x.ID}},
		{"insert into cufs.bank_accounts(tenant_id,mode,bank,holder,last4,state) values($1,'sandbox','Bank','Ltd','0009','approved')", []any{x.ID}},
		{"insert into cufs.bank_requests(tenant_id,mode,account_id,kind,state,maker,checker,reason,decided_at) values($1,'sandbox',$2,'default','approved','a','b','r',now())", []any{x.ID, second}},
		{"insert into cufs.bank_requests(tenant_id,mode,account_id,kind,maker) values($1,'sandbox',$2,'default','a')", []any{x.ID, waiting.AccountID}},
	} {
		if e := x.exec(x.api, q.sql, q.args...); testdb.Code(e) != raised {
			t.Errorf("%s: %v", q.sql, e)
		}
	}
	// Both steps of a change without an approved request.
	e := store.Scoped(ctx, x.api, x.ID, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "update cufs.bank_accounts set is_default=false where id=$1", first); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, "update cufs.bank_accounts set is_default=true where id=$1", second)
		return e
	})
	wantCode(t, e, raised)
	wantCode(t, x.exec(x.migrator, "update cufs.bank_accounts set last4='9999' where id=$1", first), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.bank_requests set reason='x' where account_id=$1", first), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.bank_requests where id=$1", waiting.ID), raised)
	wantCode(t, x.exec(x.api, "update cufs.bank_accounts set last4='9999' where id=$1", first), denied)
	wantCode(t, x.exec(x.api, "delete from cufs.bank_accounts where id=$1", first), denied)
	wantCode(t, x.exec(x.api, "update cufs.bank_requests set state='approved',checker=maker,reason='r',decided_at=now() where id=$1", waiting.ID), "23514")
	wantCode(t, x.exec(x.api, "insert into cufs.bank_accounts(tenant_id,mode,bank,holder,last4) values($1,'sandbox','Bank 0123456789','Ltd','0009')", x.ID), "23514")
	other := testdb.NewTenant(t, x.migrator)
	wantCode(t, x.exec(x.api, "insert into cufs.bank_accounts(tenant_id,mode,bank,holder,last4) values($1,'sandbox','Bank','Ltd','0009')", other.ID), denied)
}
