package api_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func (c client) run(role, scenario string) map[string]any {
	c.t.Helper()
	r := c.do(role, "POST", "/sandbox/scenarios/"+scenario+"/run", "{}")
	c.want(r, 201, "")
	if r.Body["passed"] != true {
		c.t.Fatalf("%s did not pass: %v", scenario, r.Body)
	}
	return r.Body
}

func TestSandboxScenarios(t *testing.T) {
	c := setup(t)
	list := c.do("auditor", "GET", "/sandbox/scenarios", "")
	c.want(list, 200, "")
	items := list.Body["items"].([]any)
	if len(items) != 7 || items[0].(map[string]any)["last_run"] != nil || items[2].(map[string]any)["name"] != "Timeout, then verified success" {
		t.Fatal(items)
	}
	want := map[string]struct {
		outcome, state, event string
		outcomes              float64
	}{
		"card_success":         {"Succeeded", "Succeeded", "payment.succeeded", 1},
		"card_declined":        {"Failed", "Failed", "payment.failed", 0},
		"timeout_then_success": {"Succeeded", "Succeeded", "payment.succeeded", 1},
		"duplicate_request":    {"Same result", "Waiting", "", 0},
		"amount_mismatch":      {"Exception", "Waiting", "", 0},
		"partial_refund":       {"Approved", "Succeeded", "refund.succeeded", 1},
		"settlement_mismatch":  {"Exception", "Succeeded", "payment.succeeded", 1},
	}
	runs := map[string]map[string]any{}
	for scenario, w := range want {
		r := c.run("developer", scenario)
		runs[scenario] = r
		event, _ := r["webhook_event"].(string)
		if r["outcome"] != w.outcome || r["payment_state"] != w.state || event != w.event || r["outcomes"] != w.outcomes || r["by_you"] != true || len(r["steps"].([]any)) < 2 {
			t.Errorf("%s: %v", scenario, r)
		}
	}

	// The records are ordinary sandbox records, made by test people rather than by whoever ran the scenario.
	paid := c.do("auditor", "GET", "/intents/"+runs["card_success"]["payment_id"].(string), "")
	c.want(paid, 200, "")
	if paid.Body["state"] != "sandbox_confirmed" || !strings.HasPrefix(paid.Body["reference"].(string), "TEST-CARD-SUCCESS-") || paid.Body["channel"] != "card" {
		t.Fatal(paid.Body)
	}
	refund := c.do("auditor", "GET", "/intents/"+runs["partial_refund"]["refund_id"].(string), "")
	if refund.Body["state"] != "approved" || refund.Body["amount_minor"] != float64(400_000) {
		t.Fatal(refund.Body)
	}
	if n, e := c.scoped("select count(*) from cufs.approvals where tenant_id=$1 and intent_id=$2 and maker<>checker and not by_owner", c.ID, refund.Body["id"]); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if n, e := c.scoped("select count(*) from cufs.settlements where tenant_id=$1", c.ID); e != nil || n != 0 {
		t.Fatal("a scenario paid a settlement", n, e)
	}

	// Each scenario shows its last run; another person sees it as not theirs.
	list = c.do("owner", "GET", "/sandbox/scenarios", "")
	for _, item := range list.Body["items"].([]any) {
		last := item.(map[string]any)["last_run"].(map[string]any)
		if last["passed"] != true || last["by_you"] != false {
			t.Fatal(item)
		}
	}
	again := c.run("owner", "card_success")
	list = c.do("auditor", "GET", "/sandbox/scenarios", "")
	if last := list.Body["items"].([]any)[0].(map[string]any)["last_run"].(map[string]any); last["id"] != again["id"] {
		t.Fatal(last, again)
	}

	c.want(c.do("developer", "POST", "/sandbox/scenarios/live_payment/run", "{}"), 404, "not_found")
	c.want(c.do("maker", "POST", "/sandbox/scenarios/card_success/run", "{}"), 403, "forbidden")
	c.want(c.do("developer", "POST", "/sandbox/scenarios/card_success/run", `{"amount_minor":1}`), 400, "invalid_json")
}

func TestOpenAPIIsPublic(t *testing.T) {
	c := setup(t)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/openapi.json", nil))
	var doc map[string]any
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" || json.Unmarshal(w.Body.Bytes(), &doc) != nil || doc["paths"] == nil {
		t.Fatal(w.Code, w.Header())
	}
}
