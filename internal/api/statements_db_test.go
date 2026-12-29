package api_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestBankStatementsThroughTheAPI(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 10_000)
	c.want(c.do("maker", "GET", "/bank-statements/sample", ""), 403, "forbidden")
	sample := c.do("sandbox_operator", "GET", "/bank-statements/sample", "")
	c.want(sample, 200, "")
	line := sample.Body["lines"].([]any)[0].(map[string]any)
	line["amount_minor"], sample.Body["closing_minor"] = 9_900, 9_900
	data, _ := json.Marshal(sample.Body)
	body, key := string(data), testdb.Key()
	c.want(c.do("sandbox_operator", "POST", "/bank-statements", strings.Replace(body, `"closing_minor":9900`, `"closing_minor":1`, 1)), 422, "invalid_bank_statement")
	c.want(c.do("maker", "POST", "/bank-statements", body), 403, "forbidden")
	made := c.do("sandbox_operator", "POST", "/bank-statements", body, "Idempotency-Key", key)
	c.want(made, 201, "")
	c.want(c.do("sandbox_operator", "POST", "/bank-statements", body, "Idempotency-Key", key), 200, "")
	c.want(c.do("sandbox_operator", "POST", "/bank-statements", body), 409, "statement_does_not_follow")
	c.want(c.do("sandbox_operator", "GET", "/bank-statements/sample", ""), 409, "no_new_days")
	list := c.do("auditor", "GET", "/bank-statements", "")
	if c.want(list, 200, ""); list.Body["total"] != 1.0 {
		t.Fatal(list.Body)
	}
	differences := c.do("auditor", "GET", "/bank-differences", "")
	c.want(differences, 200, "")
	d := differences.Body["items"].([]any)[0].(map[string]any)
	if differences.Body["total"] != 1.0 || d["kind"] != "wrong_amount" || d["difference_minor"] != -100.0 || differences.Body["bank_minor"] != "9900" || differences.Body["ledger_minor"] != "10000" {
		t.Fatal(differences.Body)
	}
	lines := "/bank-statements/" + made.Body["id"].(string) + "/lines"
	entry := d["entry_id"].(string)
	c.want(c.do("owner", "POST", lines+"/1/match", fmt.Sprintf(`{"entry_ids":["%s"],"reason":"x"}`, entry)), 409, "different_amount")
	c.want(c.do("owner", "POST", lines+"/x/match", `{}`), 404, "not_found")
	c.want(c.do("owner", "POST", lines+"/1/match", `{"reason":"x"}`), 422, "invalid_match")
	c.want(c.do("checker", "POST", lines+"/1/match", fmt.Sprintf(`{"entry_ids":["%s"],"reason":"x"}`, entry)), 403, "forbidden")
	fix := fmt.Sprintf(`{"kind":"provider_fee","entry_ids":["%s"],"reason":"The bank kept a charge"}`, entry)
	c.want(c.do("sandbox_operator", "POST", lines+"/1/correct", strings.Replace(fix, "provider_fee", "money_found", 1)), 409, "wrong_direction")
	q := c.do("sandbox_operator", "POST", lines+"/1/correct", fix)
	c.want(q, 201, "")
	if q.Body["amount_minor"] != 100.0 || q.Body["line"] != 1.0 {
		t.Fatal(q.Body)
	}
	c.want(c.do("sandbox_operator", "POST", lines+"/1/correct", fix), 409, "correction_waiting")
	c.want(c.do("checker", "POST", "/ledger/requests/"+q.Body["id"].(string)+"/approve", `{"reason":"ok"}`), 200, "")
	if after := c.do("auditor", "GET", "/bank-differences", ""); after.Body["total"] != 0.0 || after.Body["ledger_minor"] != "9900" {
		t.Fatal(after.Body)
	}
	got := c.do("auditor", "GET", lines, "")
	c.want(got, 200, "")
	if l := got.Body["items"].([]any)[0].(map[string]any); l["matched_how"] != "correction" || len(l["entry_ids"].([]any)) != 2 {
		t.Fatal(l)
	}
}
