package api_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestBatchesThroughTheAPI(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 10_000)
	who := c.recipient()
	secret, _ := c.newKey(c.app("Payroll"), "secret", "Server")
	body := func(at time.Time, second int) string {
		return fmt.Sprintf(`{"reason":"Weekly pay","send_at":"%s","payouts":[{"recipient_id":"%s","amount_minor":4000},{"recipient_id":"%s","amount_minor":%d}]}`, at.Format(time.RFC3339), who, who, second)
	}
	later := time.Now().Add(24 * time.Hour)
	c.want(c.do("maker", "POST", "/payout-batches", `{"reason":"x","payouts":[]}`), 422, "invalid_batch")
	c.want(c.do("maker", "POST", "/payout-batches", body(later, 1), "Idempotency-Key", "short"), 400, "invalid_idempotency_key")
	c.want(c.do("maker", "POST", "/payout-batches", body(time.Now().Add(-time.Hour), 1)), 422, "invalid_send_at")
	c.want(c.do("checker", "POST", "/payout-batches", body(later, 1)), 403, "forbidden")
	for amount, want := range map[int]struct {
		status int
		code   string
	}{0: {422, "invalid_batch"}, 6001: {409, "not_enough_available"}} {
		no := c.with(secret, "POST", "/payout-batches", body(later, amount))
		c.want(no, want.status, want.code)
		if no.Body["item"] != float64(2) {
			t.Fatal(no.Body)
		}
	}
	key := testdb.Key()
	made := c.with(secret, "POST", "/payout-batches", body(later, 6000), "Idempotency-Key", key)
	c.want(made, 201, "")
	again := c.with(secret, "POST", "/payout-batches", body(later, 6000), "Idempotency-Key", key)
	c.want(again, 200, "")
	id := made.Body["id"].(string)
	if again.Body["id"] != id || made.Body["state"] != "approval_pending" || len(made.Body["items"].([]any)) != 2 {
		t.Fatal(made.Body, again.Body)
	}
	at := "/payout-batches/" + id
	c.want(c.with(secret, "POST", at+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	c.want(c.do("maker", "POST", at+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	c.want(c.do("checker", "POST", at+"/approve", `{"reason":""}`), 422, "invalid_reason")
	done := c.do("checker", "POST", at+"/approve", `{"reason":"ok"}`)
	c.want(done, 200, "")
	payout := done.Body["items"].([]any)[0].(map[string]any)["payout_id"].(string)
	one := c.do("auditor", "GET", "/payouts/"+payout, "")
	c.want(one, 200, "")
	if done.Body["state"] != "approved" || one.Body["batch_id"] != id || one.Body["send_at"] == nil {
		t.Fatal(done.Body, one.Body)
	}
	c.want(c.do("checker", "POST", at+"/reject", `{"reason":"no"}`), 409, "conflict")
	c.want(c.do("auditor", "GET", at, ""), 200, "")
	c.want(c.do("auditor", "GET", "/payout-batches?batch=soon", ""), 400, "invalid_filter")
	list := c.do("auditor", "GET", "/payout-batches?batch=approved", "")
	c.want(list, 200, "")
	if list.Body["total"] != float64(1) || list.Body["items"].([]any)[0].(map[string]any)["items"] != nil {
		t.Fatal(list.Body)
	}
	c.want(c.do("auditor", "POST", at+"/cancel", `{"reason":"Wrong week"}`), 403, "forbidden")
	stopped := c.do("maker", "POST", at+"/cancel", `{"reason":"Wrong week"}`)
	c.want(stopped, 200, "")
	if stopped.Body["state"] != "cancelled" || stopped.Body["failed"] != float64(2) {
		t.Fatal(stopped.Body)
	}
	c.want(c.do("developer", "POST", "/webhooks", `{"url":"https://hooks.example.com/batches","events":["payout_batch.finished"]}`), 201, "")
	if n, e := c.scoped("select count(*) from cufs.outbox o cross join lateral cufs.batch_webhook(o.tenant_id,o.id) w where o.aggregate_id=$1 and w.data->>'status'='cancelled'", id); e != nil || n != 1 {
		t.Fatal(n, e)
	}
}
