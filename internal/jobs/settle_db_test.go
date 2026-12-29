package jobs_test

import (
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func (w *world) settlement(id string) store.Settlement {
	w.t.Helper()
	out, e := w.finance.Settlement(w.ctx, w.as(person{id: "reader"}, "owner"), id)
	if e != nil {
		w.t.Fatal(e)
	}
	return out
}

// settling starts a settlement of new money.
func (w *world) settling(owner person, amount int64, expected string) store.Settlement {
	w.t.Helper()
	testdb.Fund(w.t, w.admin, w.shop, amount)
	out, e := w.finance.PaySettlement(w.ctx, w.as(owner, "owner"), expected)
	if e != nil {
		w.t.Fatal(e)
	}
	return out
}
func (w *world) account(owner person) {
	w.t.Helper()
	asked, e := w.finance.AddBankAccount(w.ctx, w.as(owner, "owner"), "Example Bank", "Ada Ltd", "4821")
	if e == nil {
		_, e = w.finance.DecideBank(w.ctx, w.as(owner, "owner"), asked.ID, "approved", "ok")
	}
	if e != nil {
		w.t.Fatal(e)
	}
}

// settle lets the worker have one go at a settlement, as if its wait were over.
func (w *world) settle(b provider.Adapter, id string) error {
	w.t.Helper()
	x := testdb.Executions(w.t)
	if e := x.DelaySettlement(w.ctx, w.shop, id, 0); e != nil {
		w.t.Fatal(e)
	}
	worker := &jobs.SettleWorker{Executions: x, Provider: b}
	return worker.Work(w.ctx, &river.Job[jobs.Settle]{JobRow: &rivertype.JobRow{}, Args: jobs.Settle{TenantID: w.shop, SettlementID: id}})
}

func TestASettlementIsNeverSentTwice(t *testing.T) {
	w := newWorld(t)
	owner := w.member("owner")
	w.account(owner)
	s := w.settling(owner, 1000, "1000")
	b := &bank{execute: silent, verify: silent}
	for range 3 { // no answer: the money stays held and the bank is only asked about it
		if e := w.settle(b, s.ID); !waits(e) || w.settlement(s.ID).State != "processing" {
			t.Fatal(e)
		}
	}
	if b.executes != 1 || b.verifies != 2 || !b.keys[s.ID] {
		t.Fatal(b.executes, b.verifies)
	}
	b.verify = says(provider.Succeeded, "")
	if e := w.settle(b, s.ID); e != nil || w.settlement(s.ID).State != "paid" || b.executes != 1 {
		t.Fatal(e, b.executes)
	}
	if e := w.settle(b, s.ID); e != nil || b.verifies != 3 { // finished: the bank is not even asked
		t.Fatal(e, b.verifies)
	}

	// The worker stopped before sending: the bank never heard of it, so it is sent now.
	s = w.settling(owner, 1000, "1000")
	if _, e := testdb.Executions(t).BeginSettlement(w.ctx, w.shop, s.ID, 0); e != nil {
		t.Fatal(e)
	}
	b = &bank{execute: says(provider.Succeeded, ""), verify: says(provider.NotFound, "")}
	if e := w.settle(b, s.ID); e != nil || b.executes != 1 || b.verifies != 1 || w.settlement(s.ID).State != "paid" {
		t.Fatal(e, b)
	}
}

func TestEveryOwnerHearsThatASettlementFailed(t *testing.T) {
	w := newWorld(t)
	owner, second, maker := w.member("owner"), w.member("owner"), w.member("maker")
	w.account(owner)
	s := w.settling(owner, provider.AmountRefused, "10101")
	w.run()
	w.wait("the settlement fails", func() bool { return w.settlement(s.ID).State == "failed" })
	w.settled()
	for _, p := range []person{owner, second} {
		n := w.topic(p, "payments")
		if len(n) != 1 || n[0].Title != "Settlement not paid" || !strings.HasSuffix(n[0].Body, ": The simulated bank refused it. The money joins the next settlement.") {
			t.Fatalf("%+v", n)
		}
	}
	if n := w.topic(maker, "payments"); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
	if strings.Contains(w.log.String(), "job failed") {
		t.Fatal(w.log)
	}
}

func TestASettlementNeedsPermissionWhenItIsSent(t *testing.T) {
	for name, v := range map[string]struct{ change, why string }{
		"left the shop":  {"update cufs.memberships set active=false where subject=$1", "The person who started it may not do so any more"},
		"other role":     {"update cufs.memberships set role='auditor' where subject=$1", "The person who started it may not do so any more"},
		"account closed": {"update cufs.accounts set active=false where id::text=$1", "The person who started it may not do so any more"},
		"shop closed":    {"update cufs.tenants set active=false where id=(select tenant_id from cufs.memberships where subject=$1)", "The shop is closed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			owner := w.member("owner")
			w.account(owner)
			s := w.settling(owner, 1000, "1000")
			w.exec(v.change, owner.id)
			b := &bank{execute: says(provider.Succeeded, ""), verify: silent}
			if e := w.settle(b, s.ID); e != nil || b.executes+b.verifies != 0 {
				t.Fatal(e, b)
			}
			if got := w.settlement(s.ID); got.State != "failed" || got.Failure != v.why {
				t.Fatalf("%+v", got)
			}
		})
	}
	// Once the bank may have it, only the bank's answer counts.
	w := newWorld(t)
	owner := w.member("owner")
	w.account(owner)
	s := w.settling(owner, 1000, "1000")
	b := &bank{execute: silent, verify: says(provider.Succeeded, "")}
	if e := w.settle(b, s.ID); !waits(e) {
		t.Fatal(e)
	}
	w.exec("update cufs.memberships set active=false where subject=$1", owner.id)
	if e := w.settle(b, s.ID); e != nil || w.settlement(s.ID).State != "paid" {
		t.Fatal(e)
	}
}

func TestALostSettlementIsPickedUpAgain(t *testing.T) {
	w := newWorld(t)
	owner := w.member("owner")
	w.account(owner)
	s := w.settling(owner, 1000, "1000")
	w.exec("delete from river_job where kind='cufs_event_observe_v1' and args->'event'->>'aggregate_id'=$1", s.ID)
	if _, e := testdb.Executions(t).BeginSettlement(w.ctx, w.shop, s.ID, 0); e != nil {
		t.Fatal(e)
	}
	w.exec("alter table cufs.settlements disable trigger user")
	e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		_, e := tx.Exec(w.ctx, "update cufs.settlements set next_try_at=now()-interval '1 hour' where id=$1", s.ID)
		return e
	})
	w.exec("alter table cufs.settlements enable trigger user")
	if e != nil {
		t.Fatal(e)
	}
	w.run()
	w.wait("the settlement is paid", func() bool { return w.settlement(s.ID).State == "paid" })
}
