package api_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestShopsSeeThatAPayoutIsHeld(t *testing.T) {
	c, admin := setup(t), testdb.Migrator(t)
	testdb.Fund(t, admin, c.ID, 100_000)
	hours, limit := int64(24), int64(5000)
	m := store.Merchants{Pool: admin}
	for _, r := range []financial.RiskRule{{Kind: "transfer", WaitHours: &hours}, {Kind: "payment", StopOver: &limit}} {
		if e := m.SetRiskRule(t.Context(), c.ID, r, "Test"); e != nil {
			t.Fatal(e)
		}
	}
	made := c.do("maker", "POST", "/payouts", payoutBody(c.recipient(), 500))
	c.want(made, 201, "")
	id := made.Body["id"].(string)
	c.want(c.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 200, "")
	if x, e := testdb.Executions(t).Begin(t.Context(), c.ID, id, time.Minute); e != nil || x.Wait == 0 {
		t.Fatal(x, e)
	}
	got := c.do("auditor", "GET", "/intents/"+id, "")
	c.want(got, 200, "")
	if until, _ := got.Body["hold_until"].(string); got.Body["hold"] != "waiting" || until == "" {
		t.Fatal(got.Body)
	}
	c.want(c.do("maker", "POST", "/intents", `{"kind":"payment","amount_minor":5001,"currency":"NGN","reference":"`+testdb.Key()+`"}`), 409, "stopped_by_risk_check")
}
