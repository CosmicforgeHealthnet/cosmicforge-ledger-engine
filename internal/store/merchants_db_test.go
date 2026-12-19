package store_test

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

const ada, bola, chidi = "ada@example.test", "bola@example.test", "chidi@example.test"

func merchants(t *testing.T) (store.Merchants, store.Directory) {
	t.Helper()
	m := store.Merchants{Pool: testdb.Migrator(t)}
	for _, email := range []string{ada, bola, chidi} {
		if _, e := store.Invite(ctx, m.Pool, email); e != nil {
			t.Fatal(e)
		}
	}
	return m, store.Directory{Pool: testdb.API(t)}
}
func accountID(t *testing.T, m store.Merchants, email string) (id string) {
	t.Helper()
	if e := m.Pool.QueryRow(ctx, "select id::text from cufs.accounts where email=$1", email).Scan(&id); e != nil {
		t.Fatal(e)
	}
	return id
}

// role is what the API sees for a user who signs in; empty means no access.
func role(t *testing.T, d store.Directory, iss, user, merchant string) string {
	t.Helper()
	p, e := d.Membership(ctx, iss, user, merchant)
	if e != nil && !errors.Is(e, identity.ErrUnauthenticated) {
		t.Fatal(e)
	}
	return p.Role
}

func TestMerchantLifecycle(t *testing.T) {
	m, d := merchants(t)
	x, e := m.Create(ctx, "  Shop  ", ada)
	if e != nil || x.Name != "Shop" {
		t.Fatalf("%+v %v", x, e)
	}
	other, e := m.Create(ctx, "Other shop", chidi)
	if e != nil {
		t.Fatal(e)
	}
	want := func(user, expected string) {
		t.Helper()
		if got := role(t, d, store.AccountIssuer, accountID(t, m, user), x.ID); got != expected {
			t.Fatalf("user %s has role %q, want %q", user, got, expected)
		}
	}
	want(ada, "owner")
	want(chidi, "") // another merchant's owner
	if got := role(t, d, "https://impostor.example", accountID(t, m, ada), x.ID); got != "" {
		t.Fatalf("another login provider got role %q", got)
	}
	for _, r := range []string{"maker", "checker"} { // the second call changes the role
		if e = m.SetMember(ctx, x.ID, bola, r); e != nil {
			t.Fatal(e)
		}
		want(bola, r)
	}
	if e = m.RemoveMember(ctx, x.ID, bola); e != nil {
		t.Fatal(e)
	}
	want(bola, "")
	if e = m.RemoveMember(ctx, x.ID, bola); !errors.Is(e, store.ErrMemberNotFound) {
		t.Fatal(e)
	}
	if e = m.SetMember(ctx, x.ID, bola, "auditor"); e != nil {
		t.Fatal(e)
	}
	want(bola, "auditor")

	list, e := m.List(ctx)
	if e != nil {
		t.Fatal(e)
	}
	found := map[string]int{}
	for _, y := range list {
		found[y.ID] = len(y.Members)
	}
	if found[x.ID] != 2 || found[other.ID] != 1 {
		t.Fatalf("list: %v", found)
	}

	// Every change is on record, and no refused one.
	tx, e := m.Pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if e = store.Scope(ctx, tx, x.ID); e != nil {
		t.Fatal(e)
	}
	var log string
	if e = tx.QueryRow(ctx, "select string_agg(action,';' order by happened_at) from cufs.audit_events where actor='operator-command' and aggregate_id=$1", x.ID).Scan(&log); e != nil {
		t.Fatal(e)
	}
	a, b := accountID(t, m, ada), accountID(t, m, bola)
	if log != "merchant.created owner="+a+";member.set user="+b+" role=maker;member.set user="+b+" role=checker;member.removed user="+b+";member.set user="+b+" role=auditor" {
		t.Fatal(log)
	}
}

func TestMerchantKeepsAnOwner(t *testing.T) {
	m, d := merchants(t)
	x, e := m.Create(ctx, "Shop", ada)
	if e != nil {
		t.Fatal(e)
	}
	if e = m.RemoveMember(ctx, x.ID, ada); !errors.Is(e, store.ErrLastOwner) {
		t.Fatal(e)
	}
	if e = m.SetMember(ctx, x.ID, ada, "maker"); !errors.Is(e, store.ErrLastOwner) {
		t.Fatal(e)
	}
	if e = m.SetMember(ctx, x.ID, ada, "owner"); e != nil {
		t.Fatal(e)
	}
	// Two owners removing each other at the same moment: exactly one must stay.
	for range 10 {
		if e = errors.Join(m.SetMember(ctx, x.ID, ada, "owner"), m.SetMember(ctx, x.ID, bola, "owner")); e != nil {
			t.Fatal(e)
		}
		var wg sync.WaitGroup
		results := make([]error, 2)
		for i, user := range []string{ada, bola} {
			wg.Add(1)
			go func() { defer wg.Done(); results[i] = m.RemoveMember(ctx, x.ID, user) }()
		}
		wg.Wait()
		if (results[0] == nil) == (results[1] == nil) {
			t.Fatalf("results: %v", results)
		}
		if (role(t, d, store.AccountIssuer, accountID(t, m, ada), x.ID) == "owner") == (role(t, d, store.AccountIssuer, accountID(t, m, bola), x.ID) == "owner") {
			t.Fatal("expected exactly one owner")
		}
	}
}

func TestMerchantInputIsChecked(t *testing.T) {
	m, _ := merchants(t)
	x, e := m.Create(ctx, "Shop", ada)
	if e != nil {
		t.Fatal(e)
	}
	create := func(name, owner string) error { _, e := m.Create(ctx, name, owner); return e }
	for name, e := range map[string]error{
		"empty name":       create(" ", ada),
		"long name":        create(strings.Repeat("a", 121), ada),
		"unknown account":  create("Shop", "nobody@example.test"),
		"empty user":       create("Shop", ""),
		"space in user":    m.SetMember(ctx, x.ID, "1 2@example.test", "maker"),
		"unknown role":     m.SetMember(ctx, x.ID, bola, "admin"),
		"invalid merchant": m.SetMember(ctx, "1", bola, "maker"),
		"unknown merchant": m.SetMember(ctx, "00000000-0000-4000-8000-000000000000", bola, "maker"),
	} {
		if e == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// The API's own account must never be able to grant access.
func TestAPICannotAdministerMerchants(t *testing.T) {
	m, _ := merchants(t)
	x, e := m.Create(ctx, "Shop", ada)
	if e != nil {
		t.Fatal(e)
	}
	api := store.Merchants{Pool: testdb.API(t)}
	if _, e = api.Create(ctx, "Shop", ada); e == nil || !strings.Contains(e.Error(), denied) {
		t.Fatal(e)
	}
	if e = api.SetMember(ctx, x.ID, bola, "owner"); e == nil || !strings.Contains(e.Error(), denied) {
		t.Fatal(e)
	}
	if _, e = api.List(ctx); e == nil || !strings.Contains(e.Error(), denied) {
		t.Fatal(e)
	}
}

func TestMerchantsOfOnePerson(t *testing.T) {
	m, d := merchants(t)
	user := strings.ToLower(testdb.Key()) + "@example.test"
	if _, e := store.Invite(ctx, m.Pool, user); e != nil {
		t.Fatal(e)
	}
	list := func(iss string) []identity.Merchant {
		t.Helper()
		out, e := d.MerchantsOf(ctx, iss, accountID(t, m, user))
		if e != nil || out == nil {
			t.Fatal(out, e)
		}
		return out
	}
	if len(list(store.AccountIssuer)) != 0 {
		t.Fatal("a stranger has merchants")
	}
	b, e1 := m.Create(ctx, "B shop", user)
	a, e2 := m.Create(ctx, "A shop", ada)
	_, e3 := m.Create(ctx, "Someone else's", ada)
	if e := errors.Join(e1, e2, e3, m.SetMember(ctx, a.ID, user, "auditor")); e != nil {
		t.Fatal(e)
	}
	if got := list(store.AccountIssuer); len(got) != 2 || got[0] != (identity.Merchant{ID: a.ID, Name: "A shop", Role: "auditor"}) || got[1] != (identity.Merchant{ID: b.ID, Name: "B shop", Role: "owner"}) {
		t.Fatal(got)
	}
	if len(list("https://impostor.example")) != 0 {
		t.Fatal("another login provider's user has merchants")
	}
	if e := m.RemoveMember(ctx, a.ID, user); e != nil {
		t.Fatal(e)
	}
	if _, e := m.Pool.Exec(ctx, "update cufs.tenants set active=false where id=$1", b.ID); e != nil {
		t.Fatal(e)
	}
	if got := list(store.AccountIssuer); len(got) != 0 {
		t.Fatal("removed or closed merchants listed", got)
	}
}
