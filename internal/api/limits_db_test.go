package api_test

import (
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestLimitsThroughTheAPI(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 100_000)
	doctor := c.recipient()
	secret, _ := c.newKey(c.app("Clinic"), "secret", "Server")
	ask := `{"applies_to":"api_key","kind":"transfer","per_payment_minor":5000,"per_day_minor":8000,"per_month_minor":9000,"reason":"Start small"}`
	c.want(c.do("maker", "POST", "/limits/requests", `{"applies_to":"shop","kind":"transfer","per_payment_minor":5,"per_day_minor":4,"reason":"x"}`), 422, "invalid_limit")
	c.want(c.with(secret, "POST", "/limits/requests", ask), 403, "forbidden")
	key := testdb.Key()
	made := c.do("maker", "POST", "/limits/requests", ask, "Idempotency-Key", key)
	c.want(made, 201, "")
	c.want(c.do("maker", "POST", "/limits/requests", ask, "Idempotency-Key", key), 200, "")
	path := "/limits/requests/" + made.Body["id"].(string)
	c.want(c.do("maker", "POST", path+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	done := c.do("checker", "POST", path+"/approve", `{"reason":"ok"}`)
	c.want(done, 200, "")
	if done.Body["state"] != "approved" || done.Body["per_day_minor"] != float64(8000) || done.Body["applies_to"] != "api_key" {
		t.Fatal(done.Body)
	}
	c.want(c.do("checker", "POST", path+"/reject", `{"reason":"no"}`), 409, "conflict")
	c.want(c.with(secret, "POST", "/payouts", payoutBody(doctor, 5001)), 409, "over_payment_limit")
	c.want(c.with(secret, "POST", "/payouts", payoutBody(doctor, 5000)), 201, "")
	c.want(c.with(secret, "POST", "/payouts", payoutBody(doctor, 3001)), 409, "over_daily_limit")
	c.want(c.do("maker", "POST", "/payouts", payoutBody(doctor, 9000)), 201, "")
	l := c.do("auditor", "GET", "/limits", "")
	c.want(l, 200, "")
	if len(l.Body["items"].([]any)) != 1 || l.Body["used"].([]any)[1].(map[string]any)["today_minor"] != "14000" {
		t.Fatal(l.Body)
	}
	list := c.do("auditor", "GET", "/limits/requests?decision=approved", "")
	c.want(list, 200, "")
	if list.Body["total"] != float64(1) {
		t.Fatal(list.Body)
	}
	// Nothing in the way of a month alone.
	c.want(c.do("owner", "POST", "/limits/requests", `{"applies_to":"api_key","kind":"transfer","per_month_minor":6000,"reason":"Less"}`), 201, "")
	next := c.do("auditor", "GET", "/limits/requests?decision=approval_pending", "").Body["items"].([]any)[0].(map[string]any)["id"].(string)
	c.want(c.do("owner", "POST", "/limits/requests/"+next+"/approve", `{"reason":"ok"}`), 200, "")
	c.want(c.with(secret, "POST", "/payouts", payoutBody(doctor, 1001)), 409, "over_monthly_limit")
}
