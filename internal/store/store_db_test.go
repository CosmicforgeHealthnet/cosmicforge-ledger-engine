package store_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ctx = context.Background()

const (
	denied   = "42501" // insufficient_privilege, also raised by row-level security
	raised   = "P0001" // raised by the schema's own guard triggers
	parallel = 8
)

type fixture struct {
	t             *testing.T
	api, migrator *pgxpool.Pool
	f             store.Financial
	testdb.Tenant
}

func setup(t *testing.T) fixture {
	t.Helper()
	api, migrator := testdb.API(t), testdb.Migrator(t)
	return fixture{t, api, migrator, testdb.Financial(t, api), testdb.NewTenant(t, migrator)}
}
func intent(kind string) financial.CreateIntent {
	return financial.CreateIntent{Kind: kind, AmountMinor: 2500, Currency: "NGN", Reference: testdb.Key()}
}
func (x fixture) create(kind string) financial.Intent {
	x.t.Helper()
	if kind == "refund" {
		out, e := x.refund(x.confirmed().ID, 2500)
		if e != nil {
			x.t.Fatal(e)
		}
		return out
	}
	if kind == "transfer" {
		testdb.Fund(x.t, x.migrator, x.ID, 5000)
	}
	out, _, e := x.f.Create(ctx, x.As("maker"), intent(kind), testdb.Key())
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}

// confirmed returns a confirmed payment of 2500.
func (x fixture) confirmed() financial.Intent {
	x.t.Helper()
	out, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), x.create("payment").ID)
	if e != nil {
		x.t.Fatal(e)
	}
	return out
}
func (x fixture) refund(payment string, amount int64) (financial.Intent, error) {
	in := intent("refund")
	in.PaymentID, in.AmountMinor = payment, amount
	out, _, e := x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	return out, e
}
func (x fixture) decide(id, decision string) {
	x.t.Helper()
	if _, e := x.f.Decide(ctx, x.As("checker"), id, decision, "ok"); e != nil {
		x.t.Fatal(e)
	}
}
func (x fixture) wantCounts(want map[string]int) {
	x.t.Helper()
	for table, n := range want {
		if got := x.count(table); got != n {
			x.t.Errorf("%s rows = %d, want %d", table, got, n)
		}
	}
}
func (x fixture) count(table string) (n int) {
	x.t.Helper()
	e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "select count(*) from cufs."+table).Scan(&n)
	})
	if e != nil {
		x.t.Fatal(e)
	}
	return n
}
func (x fixture) wantBalance(want string) {
	x.t.Helper()
	b, e := x.f.Balance(ctx, x.As("owner"))
	if e != nil || b.PayableMinor != want {
		x.t.Fatalf("balance = %q, want %q (%v)", b.PayableMinor, want, e)
	}
}

// exec runs raw SQL in the tenant's scope, bypassing application checks.
func (x fixture) exec(p *pgxpool.Pool, sql string, args ...any) error {
	return store.Scoped(ctx, p, x.ID, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, sql, args...)
		return e
	})
}

// race runs fn concurrently and returns every result.
func race(fn func(i int) error) []error {
	errs := make([]error, parallel)
	var wg sync.WaitGroup
	for i := range parallel {
		wg.Go(func() { errs[i] = fn(i) })
	}
	wg.Wait()
	return errs
}
func wantErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}
func wantCode(t *testing.T, got error, want string) {
	t.Helper()
	if testdb.Code(got) != want {
		t.Fatalf("error = %v, want SQLSTATE %s", got, want)
	}
}

func TestCreateReplayAndConflict(t *testing.T) {
	x := setup(t)
	in, key := intent("payment"), testdb.Key()
	first, replay, e := x.f.Create(ctx, x.As("maker"), in, key)
	if e != nil || replay || first.State != "created" || first.AmountMinor != in.AmountMinor {
		t.Fatal(first, replay, e)
	}
	again, replay, e := x.f.Create(ctx, x.As("maker"), in, key)
	if e != nil || !replay || again != first {
		t.Fatal(again, replay, e)
	}
	changed := in
	changed.AmountMinor++
	_, _, e = x.f.Create(ctx, x.As("maker"), changed, key)
	wantErr(t, e, store.ErrConflict)
	_, _, e = x.f.Create(ctx, x.As("maker"), in, testdb.Key())
	wantErr(t, e, store.ErrConflict) // same reference under a new key
	x.wantCounts(map[string]int{"intents": 1, "idempotency": 1, "audit_events": 1, "outbox": 1})
}
func TestFailedCreateDoesNotConsumeKey(t *testing.T) {
	x := setup(t)
	taken, key := x.create("payment"), testdb.Key()
	in := intent("payment")
	in.Reference = taken.Reference
	_, _, e := x.f.Create(ctx, x.As("maker"), in, key)
	wantErr(t, e, store.ErrConflict)
	if _, replay, e := x.f.Create(ctx, x.As("maker"), intent("payment"), key); e != nil || replay {
		t.Fatal(replay, e)
	}
}
func TestIdempotencyKeyIsPerActor(t *testing.T) {
	x := setup(t)
	key := testdb.Key()
	a, _, e1 := x.f.Create(ctx, x.As("maker"), intent("payment"), key)
	b, replay, e2 := x.f.Create(ctx, x.As("owner"), intent("payment"), key)
	if e1 != nil || e2 != nil || replay || a.ID == b.ID {
		t.Fatal(e1, e2, replay)
	}
}
func TestConcurrentCreateProducesOneIntent(t *testing.T) {
	x := setup(t)
	in, key := intent("payment"), testdb.Key()
	ids := make([]string, parallel)
	errs := race(func(i int) error {
		out, _, e := x.f.Create(ctx, x.As("maker"), in, key)
		ids[i] = out.ID
		return e
	})
	if e := errors.Join(errs...); e != nil {
		t.Fatal(e)
	}
	if len(slices.Compact(ids)) != 1 {
		t.Fatal("different intents returned for one key")
	}
	x.wantCounts(map[string]int{"intents": 1, "audit_events": 1, "outbox": 1})
}

type brokenPublisher struct{}

var errPublish = errors.New("publish failed")

func (brokenPublisher) Publish(context.Context, pgx.Tx, events.Event) error { return errPublish }

func TestPublishFailureRollsEverythingBack(t *testing.T) {
	x := setup(t)
	pay := x.create("payment")
	x.f.Publisher = brokenPublisher{}
	_, _, e := x.f.Create(ctx, x.As("maker"), intent("payment"), testdb.Key())
	wantErr(t, e, errPublish)
	_, e = x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), pay.ID)
	wantErr(t, e, errPublish)
	x.wantCounts(map[string]int{"intents": 1, "idempotency": 1, "audit_events": 1, "journal": 0, "ledger_accounts": 0})
	x.wantBalance("0")
}
func TestConcurrentConfirmPostsOnce(t *testing.T) {
	x := setup(t)
	pay := x.create("payment")
	errs := race(func(int) error {
		_, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), pay.ID)
		return e
	})
	if e := errors.Join(errs...); e != nil {
		t.Fatal(e)
	}
	x.wantBalance("2462")
	x.wantCounts(map[string]int{"journal": 2, "audit_events": 2, "outbox": 2})
}

// Different payments may race to create the tenant's ledger accounts.
func TestConcurrentFirstConfirmations(t *testing.T) {
	x := setup(t)
	var pays []financial.Intent
	for range parallel {
		pays = append(pays, x.create("payment"))
	}
	errs := race(func(i int) error {
		_, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), pays[i].ID)
		return e
	})
	if e := errors.Join(errs...); e != nil {
		t.Fatal(e)
	}
	x.wantBalance("19696")
	x.wantCounts(map[string]int{"journal": 2 * parallel, "ledger_accounts": 3})
}
func TestOnlyPaymentsCanBeConfirmed(t *testing.T) {
	x := setup(t)
	for _, kind := range []string{"refund", "transfer"} {
		i := x.create(kind)
		if i.State != "approval_pending" {
			t.Fatal(i.State)
		}
		_, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), i.ID)
		wantErr(t, e, store.ErrConflict)
		if _, e = x.f.Decide(ctx, x.As("checker"), i.ID, "approved", "ok"); e != nil {
			t.Fatal(e)
		}
		_, e = x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), i.ID)
		wantErr(t, e, store.ErrConflict)
	}
	x.wantCounts(map[string]int{"journal": 3}) // only the payment being refunded, its fee, and the money for the transfer
}
func TestDecide(t *testing.T) {
	x := setup(t)
	i := x.create("refund")
	self := x.As("maker")
	self.Role = "checker" // the same person, later given the checker role
	_, e := x.f.Decide(ctx, self, i.ID, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	self.Role = "owner"
	own := x.create("transfer")
	if done, e := x.f.Decide(ctx, self, own.ID, "approved", "ok"); e != nil || done.State != "approved" {
		t.Fatal(done, e)
	}
	out, e := x.f.Decide(ctx, x.As("checker"), i.ID, "approved", "ok")
	if e != nil || out.State != "approved" {
		t.Fatal(out, e)
	}
	if again, e := x.f.Decide(ctx, x.As("checker"), i.ID, "approved", "ok"); e != nil || again != out {
		t.Fatal(again, e)
	}
	_, e = x.f.Decide(ctx, x.As("checker"), i.ID, "approved", "another reason")
	wantErr(t, e, store.ErrConflict)
	_, e = x.f.Decide(ctx, x.As("checker"), i.ID, "rejected", "ok")
	wantErr(t, e, store.ErrConflict)
	_, e = x.f.Decide(ctx, x.As("checker"), x.create("payment").ID, "approved", "ok")
	wantErr(t, e, store.ErrConflict)
	x.wantCounts(map[string]int{"approvals": 2}) // this one and the owner's own
}
func TestConcurrentOpposingDecisions(t *testing.T) {
	x := setup(t)
	i := x.create("transfer")
	errs := race(func(n int) error {
		p := x.As("checker")
		p.Subject = testdb.Key()
		_, e := x.f.Decide(ctx, p, i.ID, []string{"approved", "rejected"}[n%2], "ok")
		return e
	})
	won := 0
	for _, e := range errs {
		if e == nil {
			won++
		} else {
			wantErr(t, e, store.ErrConflict)
		}
	}
	if won != 1 {
		t.Fatalf("%d decisions succeeded: %v", won, errs)
	}
	x.wantCounts(map[string]int{"approvals": 1})
}

func TestOtherTenantsAreInvisible(t *testing.T) {
	x := setup(t)
	pay, refund := x.create("payment"), x.create("refund")
	other := testdb.NewTenant(t, x.migrator)
	_, e := x.f.Get(ctx, other.As("owner"), pay.ID)
	wantErr(t, e, store.ErrNotFound)
	_, e = x.f.ConfirmSandbox(ctx, other.As("sandbox_operator"), pay.ID)
	wantErr(t, e, store.ErrNotFound)
	_, e = x.f.Decide(ctx, other.As("checker"), refund.ID, "approved", "ok")
	wantErr(t, e, store.ErrNotFound)
	list, total, e := x.f.List(ctx, other.As("owner"), store.IntentFilter{Limit: 100})
	if e != nil || len(list) != 0 || total != 0 {
		t.Fatal(list, e)
	}
	// References are unique per tenant, so one merchant cannot probe another's.
	in := intent("payment")
	in.Reference = pay.Reference
	if _, _, e = x.f.Create(ctx, other.As("maker"), in, testdb.Key()); e != nil {
		t.Fatal(e)
	}
}

// Row-level security must hold even when a query forgets its tenant filter.
func TestRowLevelSecurity(t *testing.T) {
	x := setup(t)
	pay, refund := x.create("payment"), x.create("refund")
	if _, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), pay.ID); e != nil {
		t.Fatal(e)
	}
	if _, e := x.f.Decide(ctx, x.As("checker"), refund.ID, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"applications", "customers"} {
		if _, e := x.f.RegistryCreate(ctx, x.As("owner"), kind, testdb.Key()); e != nil {
			t.Fatal(e)
		}
	}
	other := testdb.NewTenant(t, x.migrator)
	for _, table := range []string{"intents", "idempotency", "approvals", "ledger_accounts", "journal", "audit_events", "outbox", "applications", "customers"} {
		if x.count(table) == 0 {
			t.Errorf("%s: no rows, so isolation is not being tested", table)
		}
		var n int
		if e := x.api.QueryRow(ctx, "select count(*) from cufs."+table).Scan(&n); e != nil || n != 0 {
			t.Errorf("%s: %d rows visible without a scope (%v)", table, n, e)
		}
		e := store.Scoped(ctx, x.api, other.ID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, "select count(*) from cufs."+table).Scan(&n)
		})
		if e != nil || n != 0 {
			t.Errorf("%s: %d rows visible to another tenant (%v)", table, n, e)
		}
	}
	wantCode(t, x.exec(x.api, "insert into cufs.customers(tenant_id,mode,reference) values($1,'sandbox','x')", other.ID), denied)
}

// Every table holding a tenant_id must be protected, including tables added later.
func TestEveryTenantTableForcesRowLevelSecurity(t *testing.T) {
	rows, e := testdb.Migrator(t).Query(ctx, `select c.relname::text from pg_class c join pg_attribute a on a.attrelid=c.oid
		where c.relnamespace='cufs'::regnamespace and c.relkind='r' and a.attname='tenant_id'
		and not (c.relrowsecurity and c.relforcerowsecurity) order by 1`)
	if e != nil {
		t.Fatal(e)
	}
	open, e := pgx.CollectRows(rows, pgx.RowTo[string])
	// Runtime roles have no access to these at all: see TestRuntimePrivileges, TestTheWorkerCannotMakeCodesByItself
	// TestAppCredentialsAreOutOfReach and TestTheDatabaseProtectsTheTeam. Checkout links and apps are found before the shop is known, through functions.
	if e != nil || !slices.Equal(open, []string{"checkout_links", "connected_apps", "invitations", "local_tokens", "memberships", "notifications", "team_events"}) {
		t.Fatalf("tables without forced row-level security: %v (%v)", open, e)
	}
}

// Who the apps and their people are, and every secret, code and pass, is reached only through functions that say little.
func TestAppCredentialsAreOutOfReach(t *testing.T) {
	x := setup(t)
	worker := testdb.Worker(t)
	for _, table := range []string{"connected_apps", "app_secrets", "people", "app_people", "app_codes", "app_tokens"} {
		for _, sql := range []string{"select 1 from cufs." + table, "insert into cufs." + table + " default values", "delete from cufs." + table} {
			wantCode(t, x.exec(x.api, sql), denied)
			wantCode(t, x.exec(worker, sql), denied)
		}
	}
	for _, sql := range []string{"select cufs.app_login('x','x')", "select cufs.app_note(gen_random_uuid(),'x','x',gen_random_uuid())", "select cufs.apply_app_event(gen_random_uuid(),gen_random_uuid())",
		"update cufs.app_events set state='applied'", "insert into cufs.app_outcomes default values", "update cufs.app_event_types set about='x'"} {
		wantCode(t, x.exec(x.api, sql), denied)
	}
	for _, sql := range []string{"select 1 from cufs.app_events", "select * from cufs.app_principal('x',gen_random_uuid())", "select * from cufs.my_apps('x')"} {
		wantCode(t, x.exec(worker, sql), denied)
	}
}

// Staff, what they did and what they were lent is reached only through functions that check who asks. The rules are not up to the API.
func TestStaffRecordsAreOutOfReach(t *testing.T) {
	x := setup(t)
	worker := testdb.Worker(t)
	for _, table := range []string{"staff", "staff_emergencies", "staff_events"} {
		for _, sql := range []string{"select 1 from cufs." + table, "insert into cufs." + table + " default values", "delete from cufs." + table} {
			wantCode(t, x.exec(x.api, sql), denied)
			wantCode(t, x.exec(worker, sql), denied)
		}
	}
	for _, sql := range []string{"select cufs.put_staff(null,'a@example.test','Ada','security_admin','x')", "select cufs.end_staff(null,gen_random_uuid(),'x')", "select cufs.staff_check('x','{support}',false)",
		"select * from cufs.staff_case_rows(gen_random_uuid(),null,true,true)", "select cufs.staff_roles(gen_random_uuid())", "select * from cufs.staff_sees(gen_random_uuid())"} {
		wantCode(t, x.exec(x.api, sql), denied)
	}
	for _, sql := range []string{"select * from cufs.staff_cases('x')", "select cufs.staff_case_act('x',gen_random_uuid(),gen_random_uuid(),'stop','x')", "select * from cufs.staff_me('x')"} {
		wantCode(t, x.exec(worker, sql), denied)
	}
	for _, sql := range []string{"delete from cufs.staff", "delete from cufs.staff_events", "update cufs.staff_events set note='x'", "delete from cufs.staff_emergencies"} {
		if _, e := x.migrator.Exec(ctx, "insert into cufs.staff_events(action) values('staff.test')"); e != nil {
			t.Fatal(e)
		}
		if sql == "delete from cufs.staff_events" || sql == "update cufs.staff_events set note='x'" {
			wantCode(t, x.exec(x.migrator, sql), raised)
		}
	}
}
func TestRuntimePrivileges(t *testing.T) {
	x := setup(t)
	pay, refund := x.create("payment"), x.create("refund")
	for _, sql := range []string{
		"select 1 from cufs.tenants", "select 1 from cufs.memberships", "select 1 from cufs.local_tokens", "select 1 from cufs.checkout_links",
		"insert into cufs.checkout_links values(repeat('a',64),gen_random_uuid(),'sandbox',gen_random_uuid())", "delete from cufs.checkout_sessions",
		"delete from cufs.intents", "delete from cufs.journal", "update cufs.journal set amount_minor=1",
		"update cufs.intents set amount_minor=1", "update cufs.audit_events set action='x'", "truncate cufs.journal",
		"create table cufs.x(i int)", "create table public.x(i int)",
	} {
		if c := testdb.Code(x.exec(x.api, sql)); c != denied {
			t.Errorf("api: %q returned %q, want denied", sql, c)
		}
	}
	worker := testdb.Worker(t)
	for _, sql := range []string{"select 1 from cufs.intents", "select 1 from cufs.journal", "insert into cufs.outbox default values"} {
		if c := testdb.Code(x.exec(worker, sql)); c != denied {
			t.Errorf("worker: %q returned %q, want denied", sql, c)
		}
	}
	// The API role may update state, so deferred triggers must reject a state without evidence.
	wantCode(t, x.exec(x.api, "update cufs.intents set state='sandbox_confirmed' where id=$1", pay.ID), raised)
	wantCode(t, x.exec(x.api, "update cufs.intents set state='approved' where id=$1", refund.ID), raised)
	wantCode(t, x.exec(x.api, "update cufs.intents set state='sandbox_confirmed' where id=$1", refund.ID), raised)
}

// Even the schema owner cannot rewrite financial history without disabling triggers.
func TestHistoryIsImmutableForOwner(t *testing.T) {
	x := setup(t)
	pay := x.create("payment")
	if _, e := x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), pay.ID); e != nil {
		t.Fatal(e)
	}
	for _, table := range []string{"journal", "ledger_accounts", "audit_events", "outbox", "idempotency"} {
		wantCode(t, x.exec(x.migrator, "delete from cufs."+table), raised)
		wantCode(t, x.exec(x.migrator, "update cufs."+table+" set mode=mode"), raised)
	}
	wantCode(t, x.exec(x.migrator, "update cufs.intents set amount_minor=1"), raised)
	wantCode(t, x.exec(x.migrator, "update cufs.intents set state='created'"), raised)
}

func TestRolesAreEnforcedByTheStore(t *testing.T) {
	x := setup(t)
	pay, refund := x.create("payment"), x.create("refund")
	nobody := x.As("unknown")
	_, _, e := x.f.Create(ctx, x.As("checker"), intent("payment"), testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.Decide(ctx, x.As("maker"), refund.ID, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.ConfirmSandbox(ctx, x.As("maker"), pay.ID)
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.RegistryCreate(ctx, x.As("maker"), "customers", "x")
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.Get(ctx, nobody, pay.ID)
	wantErr(t, e, store.ErrForbidden)
	_, _, e = x.f.List(ctx, nobody, store.IntentFilter{Limit: 1})
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.Summary(ctx, nobody, store.IntentFilter{})
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.FailSandbox(ctx, x.As("maker"), pay.ID)
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.Balance(ctx, nobody)
	wantErr(t, e, store.ErrForbidden)
	_, _, e = x.f.RegistryList(ctx, nobody, "customers", "", 1, 0)
	wantErr(t, e, store.ErrForbidden)
}
func TestListIsNewestFirstAndPaged(t *testing.T) {
	x := setup(t)
	var want, got []string
	for range 5 {
		want = append(want, x.create("payment").ID)
	}
	slices.Reverse(want)
	for offset := 0; offset < 6; offset += 2 {
		page, total, e := x.f.List(ctx, x.As("auditor"), store.IntentFilter{Limit: 2, Offset: offset})
		if e != nil || total != 5 {
			t.Fatal(e)
		}
		for _, i := range page {
			got = append(got, i.ID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatal(got, want)
	}
}
func TestRegistry(t *testing.T) {
	x := setup(t)
	for _, kind := range []string{"applications", "customers"} {
		a, e := x.f.RegistryCreate(ctx, x.As("developer"), kind, "first")
		if e != nil || a.Value != "first" {
			t.Fatal(a, e)
		}
		_, e = x.f.RegistryCreate(ctx, x.As("developer"), kind, "first")
		wantErr(t, e, store.ErrConflict)
		list, total, e := x.f.RegistryList(ctx, x.As("auditor"), kind, "", 10, 0)
		if e != nil || len(list) != 1 || total != 1 || list[0].ID != a.ID || list[0].Value != a.Value || list[0].LastActivity != nil {
			t.Fatal(list, e)
		}
	}
	_, e := x.f.RegistryCreate(ctx, x.As("owner"), "tenants", "x")
	wantErr(t, e, store.ErrNotFound)
	x.wantCounts(map[string]int{"audit_events": 2, "outbox": 2})
}

func TestDirectory(t *testing.T) {
	x := setup(t)
	d := store.Directory{Pool: x.api}
	other := testdb.NewTenant(t, x.migrator)
	hash := testdb.Hash(x.Tokens["maker"])
	p, e := d.LocalToken(ctx, hash, x.ID)
	verified := x.As("maker")
	verified.Verified = true // a local token has no second step
	if e != nil || p != verified {
		t.Fatal(p, e)
	}
	_, e = d.LocalToken(ctx, hash, other.ID)
	wantErr(t, e, identity.ErrUnauthenticated)
	if p, e = d.Membership(ctx, "local", "maker", x.ID); e != nil || p != x.As("maker") {
		t.Fatal(p, e)
	}
	_, e = d.Membership(ctx, "https://other-issuer.example", "maker", x.ID)
	wantErr(t, e, identity.ErrUnauthenticated)

	for _, c := range []struct{ role, sql string }{
		{"owner", "update cufs.local_tokens set expires_at=now()-interval '1 second' where tenant_id=$1 and subject='owner'"},
		{"checker", "update cufs.local_tokens set revoked_at=now() where tenant_id=$1 and subject='checker'"},
		{"auditor", "update cufs.memberships set active=false where tenant_id=$1 and subject='auditor'"},
		{"developer", "update cufs.tenants set active=false where id=$1"},
	} {
		hash := testdb.Hash(x.Tokens[c.role])
		if _, e := d.LocalToken(ctx, hash, x.ID); e != nil {
			t.Fatalf("%s token should work first: %v", c.role, e)
		}
		if _, e := x.migrator.Exec(ctx, c.sql, x.ID); e != nil {
			t.Fatal(e)
		}
		_, e := d.LocalToken(ctx, hash, x.ID)
		wantErr(t, e, identity.ErrUnauthenticated)
	}
	_, e = d.Membership(ctx, "local", "maker", x.ID) // the tenant is now inactive
	wantErr(t, e, identity.ErrUnauthenticated)
}
func TestCheckRuntime(t *testing.T) {
	api := testdb.API(t)
	if e := store.CheckRuntime(ctx, api, "cufs_api", "local"); e != nil {
		t.Fatal(e)
	}
	if e := store.CheckRuntime(ctx, testdb.Worker(t), "cufs_worker", "local"); e != nil {
		t.Fatal(e)
	}
	if store.CheckRuntime(ctx, api, "cufs_worker", "local") == nil {
		t.Fatal("wrong role accepted")
	}
	if store.CheckRuntime(ctx, api, "cufs_api", "production") == nil {
		t.Fatal("wrong environment accepted")
	}
}

// The record of the main keys, and moving things between them, is reached only through functions that say little.
func TestMainKeysAreOutOfReach(t *testing.T) {
	x := setup(t)
	worker := testdb.Worker(t)
	for _, sql := range []string{"select 1 from cufs.main_keys", "delete from cufs.main_keys", "update cufs.main_keys set seen_at=now()", "select cufs.main_key_retire('x','x')", "select cufs.main_key_leaked('x','x')", "select * from cufs.main_key_left('x')"} {
		wantCode(t, x.exec(x.api, sql), denied)
		wantCode(t, x.exec(worker, sql), denied)
	}
	for _, sql := range []string{"select * from cufs.authenticators_to_move('x',gen_random_uuid(),1)", "select cufs.authenticator_moved(gen_random_uuid(),'x','x','x')", "select * from cufs.endpoints_to_move('x')", "select * from cufs.webhook_keys(gen_random_uuid(),gen_random_uuid())"} {
		wantCode(t, x.exec(x.api, sql), denied)
	}
	for _, sql := range []string{"select cufs.mark_authenticator('x','x')", "select cufs.mark_backup_codes('x','x')"} {
		wantCode(t, x.exec(worker, sql), denied)
	}
}
