package jobs_test

import (
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestBankAccountNotifications(t *testing.T) {
	w := newWorld(t)
	owner, second, maker, checker, auditor := w.member("owner"), w.member("owner"), w.member("maker"), w.member("checker"), w.member("auditor")
	w.run()
	add := func(last4 string) (request, account string) {
		t.Helper()
		out, e := w.finance.AddBankAccount(w.ctx, w.as(maker, "maker"), "Example Bank", "Ada Ltd", last4)
		if e != nil {
			t.Fatal(e)
		}
		return out.ID, out.AccountID
	}
	first, account := add("4821")
	w.settled()
	for _, p := range []person{owner, second, checker} {
		n := w.topic(p, "approvals")
		if len(n) != 1 || n[0].Title != "A bank account needs your approval" || n[0].Link != "/finance/settlement-accounts?record="+account+"&shop="+w.shop ||
			n[0].Body != "Someone wants to add Example Bank ···· 4821 to Ada <b>Stores</b>." {
			t.Fatalf("%+v", n)
		}
	}
	if m := w.mail.to(checker.email); len(m) != 1 || m[0].Amount != "" || m[0].Tone != "waiting" || m[0].Button != "Review request" || len(m[0].Facts) != 3 || m[0].Facts[0] != [2]string{"Bank account", "Example Bank ···· 4821"} {
		t.Fatalf("%+v", m)
	}
	if _, e := w.finance.DecideBank(w.ctx, w.as(owner, "owner"), first, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	w.settled()
	// The other owner must know where the money goes. Whoever decided knows already.
	for _, p := range []person{second, maker} {
		if n := w.topic(p, "decisions"); len(n) != 1 || n[0].Title != "Bank account approved" {
			t.Fatalf("%+v", n)
		}
	}
	for _, p := range []person{owner, checker, auditor} {
		if n := w.topic(p, "decisions"); len(n) != 0 {
			t.Fatalf("%+v", n)
		}
	}
	request, other := add("7395")
	if _, e := w.finance.DecideBank(w.ctx, w.as(checker, "checker"), request, "approved", "ok"); e != nil {
		t.Fatal(e)
	}
	for _, decision := range []string{"rejected", "approved"} {
		change, e := w.finance.RequestDefault(w.ctx, w.as(maker, "maker"), other)
		if e != nil {
			t.Fatal(e)
		}
		w.settled()
		if n := w.topic(checker, "approvals")[0]; n.Title != "A new settlement account needs your approval" {
			t.Fatalf("%+v", n)
		}
		if _, e = w.finance.DecideBank(w.ctx, w.as(checker, "checker"), change.ID, decision, "ok"); e != nil {
			t.Fatal(e)
		}
		w.settled()
		want := map[string]string{"rejected": "Settlement account not changed", "approved": "Settlement account changed"}[decision]
		if n := w.topic(maker, "decisions")[0]; n.Title != want || !strings.Contains(n.Body, "7395") {
			t.Fatalf("%+v", n)
		}
	}
	if len(w.list(auditor)) != 0 || strings.Contains(w.log.String(), "job failed") {
		t.Fatal(w.log)
	}
}

func TestSettlementNotifications(t *testing.T) {
	w := newWorld(t)
	owner, second, maker := w.member("owner"), w.member("owner"), w.member("maker")
	testdb.Fund(t, w.admin, w.shop, 125050)
	asked, e := w.finance.AddBankAccount(w.ctx, w.as(owner, "owner"), "Example Bank", "Ada Ltd", "4821")
	if e == nil {
		_, e = w.finance.DecideBank(w.ctx, w.as(owner, "owner"), asked.ID, "approved", "ok")
	}
	if e != nil {
		t.Fatal(e)
	}
	paid, e := w.finance.PaySettlement(w.ctx, w.as(owner, "owner"), "125050")
	if e == nil {
		_, e = w.finance.MatchSettlement(w.ctx, w.as(owner, "owner"), paid.ID)
	}
	if e != nil {
		t.Fatal(e)
	}
	w.run()
	w.settled()
	n := w.topic(second, "payments")
	if len(n) != 1 || n[0].Title != "Settlement paid" || n[0].Link != "/finance/settlements?record="+paid.ID+"&shop="+w.shop || !strings.HasPrefix(n[0].Body, "₦1,250.50 was paid out to Example Bank ···· 4821 for ") {
		t.Fatalf("%+v", n)
	}
	for _, p := range []person{owner, maker} {
		if n := w.topic(p, "payments"); len(n) != 0 {
			t.Fatalf("%+v", n)
		}
	}
	if strings.Contains(w.log.String(), "job failed") {
		t.Fatal(w.log)
	}
}
