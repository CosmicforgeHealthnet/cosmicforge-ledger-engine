package api_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestCancellingAndChangingThroughTheAPI(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 100_000)
	who := c.recipient()
	secret, _ := c.newKey(c.app("Server"), "secret", "Server")
	ask := func(expires string, code int, problem string) string {
		t.Helper()
		r := c.with(secret, "POST", "/payouts", fmt.Sprintf(`{"amount_minor":2500,"currency":"NGN","recipient_id":"%s"%s}`, who, expires))
		c.want(r, code, problem)
		id, _ := r.Body["id"].(string)
		return id
	}
	ask(`,"expires_at":"2020-01-01T00:00:00Z"`, 422, "invalid_expires_at")
	at := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	path := "/intents/" + ask(`,"expires_at":"`+at+`"`, 201, "")
	if one := c.do("auditor", "GET", path, ""); one.Body["expires_at"] != at {
		t.Fatal(one.Body)
	}
	c.want(c.do("maker", "POST", path+"/cancel", `{"reason":""}`), 422, "invalid_reason")
	c.want(c.do("auditor", "POST", path+"/cancel", `{"reason":"x"}`), 403, "forbidden")
	c.want(c.do("checker", "POST", path+"/change", `{"change_reason":"x","amount_minor":5}`), 403, "forbidden")
	c.want(c.do("maker", "POST", path+"/change", `{"change_reason":"x"}`), 422, "invalid_change")
	c.want(c.do("maker", "POST", path+"/change", `{"change_reason":"x","amount_minor":5}`, "Idempotency-Key", "short"), 400, "invalid_idempotency_key")
	key := testdb.Key()
	changed := c.with(secret, "POST", path+"/change", `{"change_reason":"Too much","amount_minor":500}`, "Idempotency-Key", key)
	c.want(changed, 201, "")
	c.want(c.with(secret, "POST", path+"/change", `{"change_reason":"Too much","amount_minor":500}`, "Idempotency-Key", key), 200, "")
	next := changed.Body["id"].(string)
	old := c.do("auditor", "GET", path, "")
	if old.Body["closed"] != "changed" || old.Body["replaced_by"] != next || old.Body["state"] != "rejected" || "/intents/"+changed.Body["replaces"].(string) != path {
		t.Fatal(old.Body, changed.Body)
	}
	stopped := c.with(secret, "POST", "/intents/"+next+"/cancel", `{"reason":"Customer changed their mind"}`)
	c.want(stopped, 200, "")
	if stopped.Body["closed"] != "cancelled" || stopped.Body["closed_reason"] != "Customer changed their mind" {
		t.Fatal(stopped.Body)
	}
	c.want(c.do("owner", "POST", "/intents/"+next+"/cancel", `{"reason":"Again"}`), 409, "conflict")
	c.want(c.do("owner", "POST", "/intents/"+c.create("payment")+"/cancel", `{"reason":"x"}`), 403, "forbidden")
}
