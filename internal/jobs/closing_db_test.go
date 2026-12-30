package jobs_test

import (
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestClosedRequestsAreTold(t *testing.T) {
	w := newWorld(t)
	testdb.Fund(t, w.admin, w.shop, 1_000_000)
	maker, owner := w.member("maker"), w.member("owner")
	to := w.recipient()
	ask := func() string {
		t.Helper()
		i, _, e := w.finance.Create(w.ctx, w.as(maker, "maker"), financial.CreateIntent{Kind: "transfer", AmountMinor: 100, Currency: "NGN", RecipientID: to}, testdb.Key())
		if e != nil {
			t.Fatal(e)
		}
		return i.ID
	}
	ep := w.endpoint("https://"+host()+"/x", "payout.failed")
	mine, theirs, late, changed := ask(), ask(), ask(), ask()
	if _, e := w.finance.Cancel(w.ctx, w.as(maker, "maker"), mine, "Mistake"); e != nil {
		t.Fatal(e)
	}
	if _, e := w.finance.Cancel(w.ctx, w.as(owner, "owner"), theirs, "Not needed."); e != nil {
		t.Fatal(e)
	}
	if _, _, e := w.finance.Change(w.ctx, w.as(owner, "owner"), changed, financial.Change{ChangeReason: "Too much", AmountMinor: 50}, testdb.Key()); e != nil {
		t.Fatal(e)
	}
	w.past("update cufs.intents set created_at=now()-interval '2 days',expires_at=now()-interval '1 minute' where id='" + late + "'")
	w.run() // the search for lost jobs, which runs at the start, closes what is over
	w.wait("the maker is told", func() bool { return len(w.topic(maker, "decisions")) == 3 })
	w.wait("the shop's server too", func() bool {
		return w.count("select count(*) from cufs.webhook_deliveries where endpoint_id=$1", ep.ID) == 4
	})
	all := ""
	for _, m := range w.topic(maker, "decisions") {
		all += m.Title + ". " + m.Body + "\n"
	}
	for _, want := range []string{"Your transfer was cancelled", "Your transfer expired", "Your transfer was changed", ": Not needed. No money"} {
		if !strings.Contains(all, want) {
			t.Errorf("%q is missing in %s", want, all)
		}
	}
	if n := w.count("select count(*) from cufs.webhook_deliveries where endpoint_id=$1 and resource_id=$2 and payload->'data'->>'closed'='expired' and payload->'data'->>'failure_reason'='Expired before it was sent'", ep.ID, late); n != 1 {
		t.Fatal(n)
	}
	if n := len(w.topic(owner, "decisions")); n != 0 {
		t.Fatal("the owner closed them:", n)
	}
}

// A held payout that was cancelled needs nobody any more.
func TestACancelledCaseIsNoAlarm(t *testing.T) {
	w := newWorld(t)
	i := w.approved()
	w.scopedExec("insert into cufs.risk_checks(tenant_id,mode,intent_id,state,why) values($1,'sandbox',$2,'in_review','Large amount')", w.shop, i.ID)
	w.lookNow(time.Hour)
	if got := w.alerted(i.ID); len(got) != 1 || got[0] != "held_payment" {
		t.Fatal(got)
	}
	if _, e := w.finance.Cancel(w.ctx, w.as(person{id: "owner"}, "owner"), i.ID, "Stop"); e != nil {
		t.Fatal(e)
	}
	w.lookNow(time.Hour)
	if got := w.alerted(i.ID); len(got) != 0 {
		t.Fatal(got)
	}
}
