package api_test

import (
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestTwoApproversThroughTheAPI(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 100_000)
	secret, _ := c.newKey(c.app("Server"), "secret", "Server")
	rule := `{"kind":"transfer","levels":[{"from_minor":5000,"approvers":2}],"reason":"Two for large ones"}`
	c.want(c.do("maker", "POST", "/approval-rules", `{"kind":"transfer","reason":"x"}`), 422, "invalid_approval_rule")
	c.want(c.do("maker", "POST", "/approval-rules", `{"kind":"transfer","levels":[{"from_minor":1,"approvers":5}],"reason":"x"}`), 409, "too_few_approvers")
	c.want(c.with(secret, "POST", "/approval-rules", rule), 403, "forbidden")
	key := testdb.Key()
	made := c.do("maker", "POST", "/approval-rules", rule, "Idempotency-Key", key)
	c.want(made, 201, "")
	c.want(c.do("maker", "POST", "/approval-rules", rule, "Idempotency-Key", key), 200, "")
	path := "/approval-rules/" + made.Body["id"].(string)
	c.want(c.do("maker", "POST", path+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	done := c.do("checker", "POST", path+"/approve", `{"reason":"ok"}`)
	c.want(done, 200, "")
	if done.Body["in_use"] != true {
		t.Fatal(done.Body)
	}
	ask := c.with(secret, "POST", "/payouts", payoutBody(c.recipient(), 5000))
	c.want(ask, 201, "")
	if ask.Body["approvals"].(map[string]any)["needed"] != float64(2) {
		t.Fatal(ask.Body)
	}
	id := ask.Body["id"].(string)
	first := c.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`)
	c.want(first, 200, "")
	if first.Body["state"] != "approval_pending" || first.Body["approvals"].(map[string]any)["given"] != float64(1) {
		t.Fatal(first.Body)
	}
	second := c.do("owner", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`)
	c.want(second, 200, "")
	if second.Body["state"] != "approved" || second.Body["approvals"] != nil {
		t.Fatal(second.Body)
	}
}
