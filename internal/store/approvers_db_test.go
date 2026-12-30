package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// joins adds another checker to the shop.
func (x fixture) joins(name string) identity.Principal {
	x.t.Helper()
	if _, e := x.migrator.Exec(ctx, "insert into cufs.memberships(tenant_id,issuer,subject,role) values($1,'local',$2,'checker')", x.ID, name); e != nil {
		x.t.Fatal(e)
	}
	return identity.Principal{Issuer: "local", Subject: name, Role: "checker", TenantID: x.ID}
}
func (x fixture) leaves(name string) {
	x.t.Helper()
	if _, e := x.migrator.Exec(ctx, "update cufs.memberships set active=false where tenant_id=$1 and subject=$2", x.ID, name); e != nil {
		x.t.Fatal(e)
	}
}
func level(from int64, people int) financial.ApprovalLevel {
	return financial.ApprovalLevel{FromMinor: from, Approvers: people}
}
func (x fixture) asksRule(kind string, levels ...financial.ApprovalLevel) (store.ApprovalRule, error) {
	out, _, e := x.f.RequestApprovalRule(ctx, x.As("maker"), financial.NewApprovalRule{Kind: kind, Levels: append([]financial.ApprovalLevel{}, levels...), Reason: "Test"}, testdb.Key())
	return out, e
}
func (x fixture) people(kind string, levels ...financial.ApprovalLevel) {
	x.t.Helper()
	r, e := x.asksRule(kind, levels...)
	if e == nil {
		r, e = x.f.DecideApprovalRule(ctx, x.As("checker"), r.ID, "approved", "ok")
	}
	if e != nil || r.State != "approved" || !r.InUse {
		x.t.Fatalf("%+v %v", r, e)
	}
}
func (x fixture) yes(p identity.Principal, id, state string, given int) financial.Intent {
	x.t.Helper()
	i, e := x.f.Decide(ctx, p, id, "approved", "ok")
	if e != nil || i.State != state || (given > 0) != (i.Approvals != nil) || (given > 0 && i.Approvals.Given != given) {
		x.t.Fatalf("%+v %v", i, e)
	}
	return i
}

func TestLargeAmountsNeedMorePeople(t *testing.T) {
	x := setup(t)
	pay := x.fund(100_000)
	who, run, third := x.recipientID(), testdb.Executions(t), x.joins("third")
	x.people("transfer", level(5000, 2), level(20_000, 3))
	ask := func(amount int64) financial.Intent {
		t.Helper()
		i, e := x.asks(who, amount, nil)
		if e != nil {
			t.Fatal(e)
		}
		return i
	}
	small := ask(4999)
	if small.Approvals != nil {
		t.Fatalf("%+v", small)
	}
	x.yes(x.As("checker"), small.ID, "approved", 0)
	large := ask(5000)
	if large.Approvals == nil || *large.Approvals != (financial.Approvals{Needed: 2}) {
		t.Fatalf("%+v", large.Approvals)
	}
	for range 2 { // the same person again changes nothing
		x.yes(x.As("checker"), large.ID, "approval_pending", 1)
	}
	_, e := x.f.Decide(ctx, x.As("checker"), large.ID, "approved", "other words")
	wantErr(t, e, store.ErrConflict)
	_, e = x.f.Decide(ctx, x.As("maker"), large.ID, "approved", "ok")
	wantErr(t, e, store.ErrForbidden)
	_, e = run.Begin(ctx, x.ID, large.ID, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	x.yes(third, large.ID, "approved", 0)
	if out, e := run.Begin(ctx, x.ID, large.ID, time.Minute); e != nil || out.Attempts != 1 {
		t.Fatal(out, e)
	}
	if e = run.Finish(ctx, x.ID, large.ID, answered(provider.Succeeded)); e != nil {
		t.Fatal(e)
	}
	huge := ask(20_000)
	x.yes(x.As("checker"), huge.ID, "approval_pending", 1)
	x.yes(x.As("owner"), huge.ID, "approval_pending", 2)
	x.yes(third, huge.ID, "approved", 0)
	// One is enough to say no, also after somebody said yes.
	no := ask(6000)
	x.yes(x.As("checker"), no.ID, "approval_pending", 1)
	if i, e := x.f.Decide(ctx, third, no.ID, "rejected", "No"); e != nil || i.State != "rejected" {
		t.Fatal(i, e)
	}
	// An owner's own request: they count as one of the two.
	mine, _, e := x.f.Create(ctx, x.As("owner"), financial.CreateIntent{Kind: "transfer", AmountMinor: 5000, Currency: "NGN", RecipientID: who}, testdb.Key())
	if e != nil {
		t.Fatal(e)
	}
	x.yes(x.As("owner"), mine.ID, "approval_pending", 1)
	x.yes(x.As("checker"), mine.ID, "approved", 0)
	// Refunds have a rule of their own. A changed request starts again.
	refund, e := x.refund(pay, 9000)
	if e != nil {
		t.Fatal(e)
	}
	x.yes(x.As("checker"), refund.ID, "approved", 0)
	open := ask(7000)
	x.yes(x.As("checker"), open.ID, "approval_pending", 1)
	next, _, e := x.f.Change(ctx, x.As("maker"), open.ID, financial.Change{ChangeReason: "x", AmountMinor: 8000}, testdb.Key())
	if e != nil || next.Approvals == nil || next.Approvals.Given != 0 {
		t.Fatalf("%+v %v", next, e)
	}
	// The API cannot go around the rule.
	for _, n := range []string{"1", "2"} {
		wantCode(t, x.exec(x.api, "with a as (insert into cufs.approvals(tenant_id,mode,intent_id,maker,checker,decision,reason,by_owner,approvers) select tenant_id,mode,id,created_by,'somebody','approved','x',false,"+n+" from cufs.intents where id=$1) update cufs.intents set state='approved' where id=$1", next.ID), raised)
	}
	vote := "insert into cufs.approval_votes(tenant_id,mode,what,subject_id,checker,by_owner,reason) select tenant_id,mode,'request',id,created_by,false,'x' from cufs.intents where id=$1"
	wantCode(t, x.exec(x.api, vote, next.ID), raised) // the maker
	wantCode(t, x.exec(x.api, "insert into cufs.approval_votes(tenant_id,mode,what,subject_id,checker,by_owner,reason) select tenant_id,mode,'request',id,'x',false,'x' from cufs.intents where id=$1", mine.ID), raised)
	wantCode(t, x.exec(x.migrator, "delete from cufs.approval_votes where subject_id=$1", large.ID), raised)
	wantCode(t, x.exec(run.Pool, "select 1 from cufs.approval_votes"), denied)
}

func TestWhoLeftDoesNotCount(t *testing.T) {
	x := setup(t)
	x.fund(100_000)
	who, run, third, fourth := x.recipientID(), testdb.Executions(t), x.joins("third"), x.joins("fourth")
	x.people("transfer", level(5000, 2))
	var ids [2]string
	for n := range ids {
		i, e := x.asks(who, 5000, nil)
		if e != nil {
			t.Fatal(e)
		}
		ids[n] = i.ID
		x.yes(third, i.ID, "approval_pending", 1)
	}
	x.yes(fourth, ids[1], "approved", 0)
	x.leaves("third")
	// Before the second approval: a new one is needed. After it, the payout is stopped before it is sent.
	x.yes(fourth, ids[0], "approval_pending", 1)
	x.yes(x.As("checker"), ids[0], "approved", 0)
	if out, e := run.Begin(ctx, x.ID, ids[0], time.Minute); e != nil || out.Attempts != 1 {
		t.Fatal(out, e)
	}
	_, e := run.Begin(ctx, x.ID, ids[1], time.Minute)
	wantErr(t, e, store.ErrNotFound)
	if i := x.wantState(ids[1], "failed"); i.FailureReason != "A person who approved it may not approve any more" {
		t.Fatalf("%+v", i)
	}
}

func TestBatchesAndPlansCountTogether(t *testing.T) {
	x := setup(t)
	pay := x.fund(100_000)
	who, run := x.recipientID(), testdb.Executions(t)
	x.people("transfer", level(5000, 2))
	x.people("refund", level(1000, 2))
	b, e := x.batch(nil, pays(who, 2500, 2500)...) // each one is small
	if e != nil || b.Approvals == nil || b.Approvals.Needed != 2 {
		t.Fatalf("%+v %v", b, e)
	}
	if b, e = x.f.DecideBatch(ctx, x.As("checker"), b.ID, "approved", "ok"); e != nil || b.State != "approval_pending" || b.Approvals.Given != 1 {
		t.Fatalf("%+v %v", b, e)
	}
	x.wantMoney("100000", "100000", "0")
	if b, e = x.f.DecideBatch(ctx, x.As("owner"), b.ID, "approved", "ok"); e != nil || b.State != "approved" || b.Approvals != nil {
		t.Fatalf("%+v %v", b, e)
	}
	if out, e := run.Begin(ctx, x.ID, itemsOf(t, b)[0].PayoutID, time.Minute); e != nil || out.Attempts != 1 {
		t.Fatal(out, e)
	}
	p, e := x.plan(financial.PlanStep{Type: "payout", RecipientID: who, AmountMinor: 4000}, financial.PlanStep{Type: "refund", PaymentID: pay, AmountMinor: 1000})
	if e != nil || p.Approvals == nil {
		t.Fatalf("%+v %v", p, e)
	}
	if p = x.approve(p.ID); p.State != "approval_pending" || p.Approvals.Given != 1 {
		t.Fatalf("%+v", p)
	}
	if p, e = x.f.DecidePlan(ctx, x.As("owner"), p.ID, "approved", "ok"); e != nil || p.State != "running" {
		t.Fatalf("%+v %v", p, e)
	}
	// Whoever left takes their approval of the batch along.
	x.leaves("checker")
	id := itemsOf(t, b)[1].PayoutID
	_, e = run.Begin(ctx, x.ID, id, time.Minute)
	wantErr(t, e, store.ErrNotFound)
	x.wantState(id, "failed")
}

func TestNobodyChangesTheRuleAlone(t *testing.T) {
	x := setup(t)
	_, e := x.asksRule("transfer", level(1, 3)) // there are an owner and a checker
	wantErr(t, e, store.ErrTooFewApprovers)
	for _, p := range []identity.Principal{x.As(identity.KeyRole), x.As("checker")} {
		_, _, e = x.f.RequestApprovalRule(ctx, p, financial.NewApprovalRule{Kind: "refund", Levels: []financial.ApprovalLevel{}, Reason: "x"}, testdb.Key())
		wantErr(t, e, store.ErrForbidden)
	}
	x.people("transfer", level(1000, 2))
	off, e := x.asksRule("transfer")
	if e != nil || off.Approvals == nil || off.Approvals.Needed != 2 {
		t.Fatalf("%+v %v", off, e)
	}
	_, e = x.asksRule("transfer", level(9, 2))
	wantErr(t, e, store.ErrConflict) // one waits already
	wantCode(t, x.exec(x.api, "update cufs.approval_rules set state='approved',checker='x',decision_reason='x',decided_at=now() where id=$1", off.ID), raised)
	if off, e = x.f.DecideApprovalRule(ctx, x.As("owner"), off.ID, "approved", "ok"); e != nil || off.State != "approval_pending" || off.InUse {
		t.Fatalf("%+v %v", off, e)
	}
	if off, e = x.f.DecideApprovalRule(ctx, x.As("checker"), off.ID, "approved", "ok"); e != nil || off.State != "approved" || !off.InUse {
		t.Fatalf("%+v %v", off, e)
	}
	list, total, e := x.f.ApprovalRules(ctx, x.As("auditor"), "approved", 10, 0)
	if e != nil || total != 2 || list[1].InUse {
		t.Fatalf("%+v %d %v", list, total, e)
	}
	x.people("refund", level(1, 2)) // the other kind still needs one person
	for _, bad := range []string{`[{"from_minor":5,"approvers":1}]`, `[{"from_minor":5,"approvers":2},{"from_minor":4,"approvers":3}]`, `[{"from_minor":5,"approvers":2,"x":1}]`, `{}`, `[{"from_minor":5}]`, `[{"approvers":2,"x":1}]`} {
		if e := x.exec(x.api, "insert into cufs.approval_rules(tenant_id,mode,kind,levels,reason,maker,request_key,request_hash) values($1,'sandbox','transfer',$2,'x','x','123456789012',repeat('a',64))", x.ID, bad); testdb.Code(e) != "23514" {
			t.Errorf("%s: %v", bad, e)
		}
	}
}

// Many people approve at the same moment: every one is counted, and it is approved exactly once.
func TestApprovingTogether(t *testing.T) {
	x := setup(t)
	x.fund(100_000)
	who := x.recipientID()
	people := []identity.Principal{x.As("owner"), x.As("checker"), x.joins("third"), x.joins("fourth"), x.joins("fifth")}
	x.people("transfer", level(1000, 3))
	for range 10 {
		i, e := x.asks(who, 1000, nil)
		if e != nil {
			t.Fatal(e)
		}
		done := make(chan string, len(people))
		for _, p := range people {
			go func() {
				i, e := x.f.Decide(ctx, p, i.ID, "approved", "ok")
				if e != nil {
					i.State = e.Error()
				}
				done <- i.State
			}()
		}
		got := map[string]int{}
		for range people {
			got[<-done]++
		}
		if got["approval_pending"] != 2 || got["approved"] != 1 || got[store.ErrConflict.Error()] != 2 {
			t.Fatal(got)
		}
	}
}
