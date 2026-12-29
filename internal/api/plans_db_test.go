package api_test

import (
	"fmt"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestPlansThroughTheAPI(t *testing.T) {
	c := setup(t)
	pay, doctor := testdb.Fund(t, testdb.Migrator(t), c.ID, 10_000), c.recipient()
	secret, _ := c.newKey(c.app("Clinic"), "secret", "Server")
	body := func(amount int) string {
		return fmt.Sprintf(`{"reason":"Visit 42","steps":[{"type":"split","payment_id":"%s","shares":[{"to":"recipient","recipient_id":"%s","amount_minor":8000}]},{"type":"payout","recipient_id":"%s","from_shares":true,"amount_minor":%d}]}`, pay, doctor, doctor, amount)
	}
	c.want(c.do("maker", "POST", "/plans", `{"reason":"x","steps":[]}`), 422, "invalid_plan")
	c.want(c.do("maker", "POST", "/plans", body(8000), "Idempotency-Key", "short"), 400, "invalid_idempotency_key")
	c.want(c.do("checker", "POST", "/plans", body(8000)), 403, "forbidden")
	c.want(c.with(secret, "POST", "/plans", body(8001)), 409, "not_enough_available")
	key := testdb.Key()
	made := c.with(secret, "POST", "/plans", body(8000), "Idempotency-Key", key)
	c.want(made, 201, "")
	again := c.with(secret, "POST", "/plans", body(8000), "Idempotency-Key", key)
	c.want(again, 200, "")
	id := made.Body["id"].(string)
	if again.Body["id"] != id || made.Body["state"] != "approval_pending" || len(made.Body["steps"].([]any)) != 2 {
		t.Fatal(made.Body, again.Body)
	}
	c.want(c.with(secret, "POST", "/plans/"+id+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	c.want(c.do("maker", "POST", "/plans/"+id+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	c.want(c.do("checker", "POST", "/plans/"+id+"/approve", `{"reason":""}`), 422, "invalid_reason")
	done := c.do("checker", "POST", "/plans/"+id+"/approve", `{"reason":"ok"}`)
	c.want(done, 200, "")
	if done.Body["state"] != "running" {
		t.Fatal(done.Body)
	}
	c.want(c.do("checker", "POST", "/plans/"+id+"/reject", `{"reason":"no"}`), 409, "conflict")
	c.want(c.do("auditor", "GET", "/plans/"+id, ""), 200, "")
	list := c.do("auditor", "GET", "/plans?progress=running", "")
	c.want(list, 200, "")
	if list.Body["total"] != float64(1) {
		t.Fatal(list.Body)
	}
	c.want(c.do("auditor", "GET", "/plans?progress=soon", ""), 400, "invalid_filter")

	// A shop hears how a plan ended.
	c.want(c.do("developer", "POST", "/webhooks", `{"url":"https://hooks.example.com/plans","events":["plan.succeeded","plan.failed"]}`), 201, "")
	other := c.do("maker", "POST", "/plans", fmt.Sprintf(`{"reason":"Tip","steps":[{"type":"payout","recipient_id":"%s","amount_minor":100}]}`, doctor))
	c.want(other, 201, "")
	no := other.Body["id"].(string)
	c.want(c.do("checker", "POST", "/plans/"+no+"/reject", `{"reason":"Not agreed"}`), 200, "")
	n, e := c.scoped("select count(*) from cufs.outbox o cross join lateral cufs.plan_webhook(o.tenant_id,o.id) w where o.aggregate_id=$1 and w.event_type='plan.failed' and w.data->>'status'='rejected' and w.data->>'decision_reason'='Not agreed'", no)
	if e != nil || n != 1 {
		t.Fatal(n, e)
	}
}
