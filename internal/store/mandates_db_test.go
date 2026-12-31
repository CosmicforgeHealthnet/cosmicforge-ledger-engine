package store_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func lent(member, action, kind string, most, total int64) financial.NewMandate {
	return financial.NewMandate{MemberID: member, Action: action, Kind: kind, Purpose: "While Ada is away", MaxMinor: most, TotalMinor: total, EndsAt: time.Now().Add(time.Hour)}
}

// lend gives a permission as the owner.
func (x fixture) lend(in financial.NewMandate) string {
	x.t.Helper()
	m, _, e := x.f.Lend(ctx, x.As("owner"), in, testdb.Key())
	if e != nil || m.State != "active" {
		x.t.Fatalf("%+v %v", m, e)
	}
	return m.ID
}
func (x fixture) borrows(p identity.Principal, mandate string, amount int64) (string, error) {
	in := intent("transfer")
	in.AmountMinor, in.MandateID = amount, mandate
	out, _, e := x.f.Create(ctx, p, in, testdb.Key())
	return out.ID, e
}
func wantWhy(t *testing.T, e error, why string) {
	t.Helper()
	var m store.MandateError
	if !errors.As(e, &m) || m.Why != why {
		t.Fatalf("got %v, want %s", e, why)
	}
}

func (x fixture) sql(q string, args ...any) {
	x.t.Helper()
	if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error { _, e := tx.Exec(ctx, q, args...); return e }); e != nil {
		x.t.Fatal(e)
	}
}

func TestWhatWasLentAndNoMore(t *testing.T) {
	x := setup(t)
	pay := x.fund(1_000_000)
	auditor := x.As("auditor")
	_, e := x.borrows(auditor, "", 100)
	wantErr(t, e, store.ErrForbidden)
	id := x.lend(lent("auditor", "ask", "transfer", 1000, 1500))
	first, e := x.borrows(auditor, id, 1000)
	if e != nil {
		t.Fatal(e)
	}
	if i, e := x.f.Get(ctx, auditor, first); e != nil || i.MandateID != id {
		t.Fatalf("%+v %v", i, e)
	}
	_, e = x.borrows(auditor, id, 1001)
	wantWhy(t, e, "amount")
	_, e = x.borrows(auditor, id, 501)
	wantWhy(t, e, "total")
	if _, e = x.borrows(auditor, id, 500); e != nil {
		t.Fatal(e)
	}
	// What was rejected is free again.
	x.decide(first, "rejected")
	if first, e = x.borrows(auditor, id, 1000); e != nil {
		t.Fatal(e)
	}
	// It belongs to one person, for one thing.
	_, e = x.borrows(x.As("developer"), id, 1)
	wantErr(t, e, store.ErrMandateMissing)
	refund := intent("refund")
	refund.PaymentID, refund.AmountMinor, refund.MandateID = pay, 1, id
	_, _, e = x.f.Create(ctx, auditor, refund, testdb.Key())
	wantWhy(t, e, "other_action")
	_, e = x.f.DecideWith(ctx, auditor, first, "approved", "ok", id)
	wantErr(t, e, store.ErrForbidden) // their own
	other, e := x.transfer(10)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.f.DecideWith(ctx, auditor, other, "approved", "ok", id)
	wantWhy(t, e, "other_action")
	_, e = x.f.Decide(ctx, auditor, other, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	// A shop's server and an app cannot use one.
	key := identity.Principal{Issuer: "api-key", Subject: "auditor", Role: identity.KeyRole, TenantID: x.ID}
	_, e = x.borrows(key, id, 1)
	wantErr(t, e, store.ErrForbidden)
	// The person may stop what they asked for, and nothing else.
	_, e = x.f.Cancel(ctx, auditor, other, "no")
	wantErr(t, e, store.ErrForbidden)
	if i, e := x.f.Cancel(ctx, auditor, first, "not needed"); e != nil || i.Closed != "cancelled" {
		t.Fatalf("%+v %v", i, e)
	}
}

func TestApprovingWithLentPermission(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	who := x.As("maker")
	id := x.lend(lent("maker", "approve", "transfer", 1000, 1500))
	own, e := x.transfer(100)
	if e != nil {
		t.Fatal(e)
	}
	_, e = x.f.DecideWith(ctx, who, own, "approved", "ok", id)
	wantErr(t, e, store.ErrForbidden)
	ask := func(amount int64) string {
		t.Helper()
		i, e := x.send(x.As("owner"), amount)
		if e != nil {
			t.Fatal(e)
		}
		return i
	}
	first, large, more := ask(1000), ask(1001), ask(600)
	i, e := x.f.DecideWith(ctx, who, first, "approved", "ok", id)
	if e != nil || i.State != "approved" || i.DecisionMandateID != id {
		t.Fatalf("%+v %v", i, e)
	}
	if again, e := x.f.DecideWith(ctx, who, first, "approved", "ok", id); e != nil || again.State != "approved" {
		t.Fatal(again, e)
	}
	_, e = x.f.DecideWith(ctx, who, large, "approved", "ok", id)
	wantWhy(t, e, "amount")
	_, e = x.f.DecideWith(ctx, who, more, "approved", "ok", id)
	wantWhy(t, e, "total")
	// Saying no moves no money, so no amount counts.
	if i, e = x.f.DecideWith(ctx, who, large, "rejected", "too much", id); e != nil || i.State != "rejected" {
		t.Fatal(i, e)
	}
	// Large amounts stay with the owners and checkers.
	x.people("transfer", level(500, 2))
	second := ask(500)
	_, e = x.f.DecideWith(ctx, who, second, "approved", "ok", id)
	wantErr(t, e, store.ErrMandateNeedMore)
	// Who became an owner needs none, and a large amount still waits for the second person.
	x.sql("update cufs.memberships set role='owner' where tenant_id=$1 and subject='maker'", x.ID)
	who.Role = "owner"
	if i, e = x.f.DecideWith(ctx, who, second, "approved", "ok", id); e != nil || i.State != "approval_pending" || i.Approvals.Given != 1 {
		t.Fatalf("%+v %v", i, e)
	}
	run := testdb.Executions(t)
	if _, e = run.Begin(ctx, x.ID, first, time.Minute); e != nil {
		t.Fatal(e)
	}
	if e = run.Finish(ctx, x.ID, first, answered(provider.Succeeded)); e != nil {
		t.Fatal(e)
	}
	x.wantState(first, "succeeded")
}

func TestWhoLendsToWhom(t *testing.T) {
	x := setup(t)
	good := lent("auditor", "ask", "transfer", 1000, 1000)
	for _, role := range []string{"maker", "checker", "developer", "auditor", "sandbox_operator"} {
		_, _, e := x.f.Lend(ctx, x.As(role), good, testdb.Key())
		wantErr(t, e, store.ErrForbidden)
	}
	for _, member := range []string{"owner", "nobody"} {
		in := good
		in.MemberID = member
		_, _, e := x.f.Lend(ctx, x.As("owner"), in, testdb.Key())
		wantErr(t, e, store.ErrMandateMember)
	}
	key := testdb.Key()
	m, _, e := x.f.Lend(ctx, x.As("owner"), good, key)
	if e != nil {
		t.Fatal(e)
	}
	if again, replay, e := x.f.Lend(ctx, x.As("owner"), good, key); e != nil || !replay || again.ID != m.ID {
		t.Fatal(again, replay, e)
	}
	other := good
	other.MaxMinor = 1
	_, _, e = x.f.Lend(ctx, x.As("owner"), other, key)
	wantErr(t, e, store.ErrConflict)
	// Owners and auditors see all, others their own.
	x.lend(lent("developer", "ask", "refund", 1, 1))
	for role, n := range map[string]int{"owner": 2, "auditor": 2, "developer": 1, "maker": 0} {
		if list, total, e := x.f.Mandates(ctx, x.As(role), "active", 50, 0); e != nil || total != n || len(list) != n {
			t.Errorf("%s: %d %v %v", role, total, list, e)
		}
	}
	_, e = x.f.Mandate(ctx, x.As("developer"), m.ID)
	wantErr(t, e, store.ErrNotFound)
	// The holder may give it back; nobody else but an owner ends it, and it does not come back.
	_, e = x.f.TakeBack(ctx, x.As("maker"), m.ID, "x")
	wantErr(t, e, store.ErrNotFound)
	for range 2 {
		if m, e = x.f.TakeBack(ctx, x.As("auditor"), m.ID, "Ada is back"); e != nil || m.State != "revoked" {
			t.Fatal(m, e)
		}
	}
	_, e = x.f.TakeBack(ctx, x.As("owner"), m.ID, "other")
	wantErr(t, e, store.ErrConflict)
	x.fund(10_000)
	_, e = x.borrows(x.As("auditor"), m.ID, 1)
	wantWhy(t, e, "revoked")
	later := good
	from := time.Now().Add(time.Hour)
	later.StartsAt, later.EndsAt = &from, from.Add(time.Hour)
	w, _, e := x.f.Lend(ctx, x.As("owner"), later, testdb.Key())
	if e != nil || w.State != "waiting" {
		t.Fatal(w, e)
	}
	_, e = x.borrows(x.As("auditor"), w.ID, 1)
	wantWhy(t, e, "not_started")
}

func TestLentForOneRecipient(t *testing.T) {
	x := setup(t)
	x.fund(10_000)
	in := lent("auditor", "ask", "transfer", 1000, 1000)
	in.RecipientID = x.recipientID()
	id := x.lend(in)
	_, e := x.borrows(x.As("auditor"), id, 1)
	wantWhy(t, e, "other_recipient")
	ask := intent("transfer")
	ask.AmountMinor, ask.MandateID, ask.RecipientID = 1000, id, in.RecipientID
	if _, _, e = x.f.Create(ctx, x.As("auditor"), ask, testdb.Key()); e != nil {
		t.Fatal(e)
	}
}

// Many uses at the same moment never go over the total.
func TestLentPermissionAtTheSameMoment(t *testing.T) {
	x := setup(t)
	x.fund(1_000_000)
	id := x.lend(lent("auditor", "ask", "transfer", 100, 300))
	var all sync.WaitGroup
	results := make([]error, 12)
	for i := range results {
		all.Add(1)
		go func() { defer all.Done(); _, results[i] = x.borrows(x.As("auditor"), id, 100) }()
	}
	all.Wait()
	n := 0
	for _, e := range results {
		if e == nil {
			n++
			continue
		}
		wantWhy(t, e, "total")
	}
	if n != 3 {
		t.Fatal(n)
	}
}

// What was asked for or approved with a lent permission stops when it does not hold any more.
func TestLentPermissionIsCheckedAgainBeforeMoneyLeaves(t *testing.T) {
	for name, c := range map[string]struct {
		change func(fixture, string)
		why    string
	}{
		"nothing changed": {func(fixture, string) {}, ""},
		"taken back": {func(x fixture, m string) {
			if _, e := x.f.TakeBack(ctx, x.As("owner"), m, "Enough"); e != nil {
				x.t.Fatal(e)
			}
		}, "was taken back"},
		"over": {func(x fixture, m string) {
			q, e := x.f.Mandate(ctx, x.As("owner"), m)
			if e != nil {
				x.t.Fatal(e)
			}
			time.Sleep(time.Until(q.EndsAt) + 100*time.Millisecond)
		}, "has ended"},
		"holder left": {func(x fixture, _ string) { x.leaves("auditor") }, "was taken back"},
		"giver no owner": {func(x fixture, _ string) {
			x.sql("update cufs.memberships set role='maker' where tenant_id=$1 and subject='owner'", x.ID)
		}, "was taken back"},
		"left and joined": {func(x fixture, _ string) {
			x.leaves("auditor")
			x.sql("update cufs.memberships set active=true where tenant_id=$1 and subject='auditor'", x.ID)
		}, "was taken back"},
		"another role": {func(x fixture, _ string) {
			x.sql("update cufs.memberships set role='developer' where tenant_id=$1 and subject='auditor'", x.ID)
		}, ""},
	} {
		for _, action := range []string{"ask", "approve"} {
			t.Run(name+" "+action, func(t *testing.T) {
				x := setup(t)
				x.fund(5000)
				in := lent("auditor", action, "transfer", 1000, 1000)
				if name == "over" {
					in.EndsAt = time.Now().Add(4 * time.Second)
				}
				m := x.lend(in)
				used, id := "asked", ""
				var e error
				if action == "ask" {
					if id, e = x.borrows(x.As("auditor"), m, 1000); e == nil {
						x.decide(id, "approved")
					}
				} else {
					used = "approved"
					if id, e = x.transfer(1000); e == nil {
						_, e = x.f.DecideWith(ctx, x.As("auditor"), id, "approved", "ok", m)
					}
				}
				if e != nil {
					t.Fatal(e)
				}
				c.change(x, m)
				_, e = testdb.Executions(t).Begin(ctx, x.ID, id, time.Minute)
				if c.why == "" {
					wantErr(t, e, nil)
					return
				}
				wantErr(t, e, store.ErrNotFound)
				if got := x.wantState(id, "failed"); got.FailureReason != "The lent permission that it was "+used+" with "+c.why {
					t.Fatal(got.FailureReason)
				}
				x.wantMoney("5000", "5000", "0")
			})
		}
	}
	// It is also checked when somebody else approves.
	x := setup(t)
	x.fund(5000)
	m := x.lend(lent("auditor", "ask", "transfer", 1000, 1000))
	id, e := x.borrows(x.As("auditor"), m, 1000)
	if e != nil {
		t.Fatal(e)
	}
	x.leaves("auditor")
	_, e = x.f.Decide(ctx, x.As("checker"), id, "approved", "ok")
	wantWhy(t, e, "revoked")
	x.decide(id, "rejected")
}

// The database refuses what the program should never try.
func TestTheDatabaseGuardsLentPermission(t *testing.T) {
	x := setup(t)
	x.fund(5000)
	id := x.lend(lent("auditor", "ask", "transfer", 1000, 1000))
	approve := x.lend(lent("auditor", "approve", "transfer", 1000, 1000))
	waiting, e := x.transfer(2000)
	if e != nil {
		t.Fatal(e)
	}
	insert := `insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,mandate_id) values($1,'sandbox','transfer',$2,'NGN',$3,'approval_pending',$4,$5)`
	for name, q := range map[string][]any{
		"too much":        {insert, x.ID, 1001, "A", store.Actor(x.As("auditor")), id},
		"somebody else":   {insert, x.ID, 1, "B", store.Actor(x.As("developer")), id},
		"an approval":     {"insert into cufs.approvals(tenant_id,mode,intent_id,maker,checker,decision,reason,mandate_id) values($1,'sandbox',$2,$3,$4,'approved','x',$5)", x.ID, waiting, store.Actor(x.As("maker")), store.Actor(x.As("auditor")), approve},
		"a longer end":    {"update cufs.mandates set ends_at=ends_at+interval '1 day' where tenant_id=$1 and id=$2", x.ID, id},
		"a larger amount": {"update cufs.mandates set total_minor=9999999 where tenant_id=$1 and id=$2", x.ID, id},
		"its deletion":    {"delete from cufs.mandates where tenant_id=$1 and id=$2", x.ID, id},
		"no owner":        {"insert into cufs.mandates(tenant_id,mode,action,kind,purpose,member,giver,max_minor,total_minor,starts_at,ends_at,request_key,request_hash) values($1,'sandbox','ask','refund','x','auditor',$2,1,1,now(),now()+interval '1 day','aaaaaaaaaaaaaaaa',repeat('a',64))", x.ID, store.Actor(x.As("maker"))},
	} {
		if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error { _, e := tx.Exec(ctx, q[0].(string), q[1:]...); return e }); e == nil {
			t.Errorf("the database allowed %s", name)
		}
	}
	// Another shop sees nothing of it.
	other := testdb.NewTenant(t, x.migrator)
	_, e = x.f.Mandate(ctx, other.As("owner"), id)
	wantErr(t, e, store.ErrNotFound)
}
