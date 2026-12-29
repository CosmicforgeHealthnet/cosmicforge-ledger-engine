package api_test

import (
	"slices"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestSettlements(t *testing.T) {
	c := setup(t)
	fund := func(c client) { testdb.Fund(t, testdb.Migrator(t), c.ID, 2500) }
	const pay = `{"amount_minor":"2500"}`
	c.want(c.do("owner", "POST", "/settlements/simulate-pay", pay), 409, "nothing_to_settle")
	fund(c)
	c.want(c.do("owner", "POST", "/settlements/simulate-pay", pay), 409, "no_bank_account")
	c.want(c.do("maker", "POST", "/intents", `{"kind":"transfer","amount_minor":2501,"currency":"NGN","reference":"BIG"}`), 409, "not_enough_available")
	c.want(c.do("owner", "POST", "/settlement-accounts/requests/"+c.askBank()+"/approve", `{"reason":"ok"}`), 200, "")
	c.want(c.do("owner", "POST", "/settlements/simulate-pay", `{"amount_minor":"2499"}`), 409, "settlement_changed")
	ready := c.do("auditor", "GET", "/settlements?status=ready", "").Body["items"].([]any)[0].(map[string]any)
	if ready["amount_minor"] != "2500" || ready["id"] != ready["due"] {
		t.Fatal(ready)
	}
	for _, path := range []string{"", "?status=ready", "?q=stl", "?from=2020-01-01&to=2099-01-01", "/" + ready["id"].(string) + "/payments"} {
		if r := c.do("auditor", "GET", "/settlements"+path, ""); r.Code != 200 || r.Body["total"] != 1.0 {
			t.Error(path, r)
		}
	}
	c.want(c.do("owner", "GET", "/settlements?status=lost", ""), 400, "invalid_filter")
	c.want(c.do("owner", "GET", "/settlements/x/payments", ""), 404, "not_found")
	c.want(c.do("owner", "GET", "/settlements/"+ready["id"].(string), ""), 404, "not_found")
	for _, role := range testdb.Roles {
		allowed := slices.Contains([]string{"owner", "sandbox_operator"}, role)
		code, problem := 403, "forbidden"
		if allowed {
			code, problem = 200, ""
		}
		paid := c.do(role, "POST", "/settlements/simulate-pay", pay)
		c.want(paid, code, problem)
		if !allowed {
			continue
		}
		id := paid.Body["id"].(string)
		if paid.Body["state"] != "processing" || paid.Body["paid_at"] != nil {
			t.Fatal(paid.Body)
		}
		c.want(c.do(role, "POST", "/settlements/"+id+"/simulate-match", "{}"), 409, "conflict") // not paid yet
		if r := c.do("auditor", "GET", "/settlements?status=processing", ""); r.Body["total"] != 1.0 {
			t.Fatal(r)
		}
		testdb.Settle(t, c.ID, id)
		for _, other := range testdb.Roles {
			c.want(c.do(other, "GET", "/settlements/"+id, ""), 200, "")
			c.want(c.do(other, "GET", "/settlements/"+id+"/payments", ""), 200, "")
		}
		c.want(c.do("checker", "POST", "/settlements/"+id+"/simulate-match", "{}"), 403, "forbidden")
		c.want(c.do(role, "POST", "/settlements/"+id+"/simulate-match", "{}"), 200, "")
		fund(c)
	}
}
