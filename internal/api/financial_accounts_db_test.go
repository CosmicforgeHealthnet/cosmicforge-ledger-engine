package api_test

import (
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func accountBody(typ, more string) string {
	return `{"type":"` + typ + `","currency":"NGN","name":"Test account","reason":"Test"` + more + `}`
}

// financialAccount opens an active account; the owner approves where a second person is needed.
func (c client) financialAccount(typ, more string) string {
	c.t.Helper()
	r := c.do("maker", "POST", "/accounts", accountBody(typ, more))
	c.want(r, 201, "")
	if w, ok := r.Body["waiting"].(map[string]any); ok {
		c.want(c.do("owner", "POST", "/account-changes/"+w["id"].(string)+"/approve", `{"reason":"ok"}`), 200, "")
	}
	return r.Body["id"].(string)
}
func moveBody(from, to, amount string) string {
	return `{"from_account_id":"` + from + `","to_account_id":"` + to + `","amount_minor":` + amount + `,"currency":"NGN","reference":"` + testdb.Key() + `","reason":"Test"}`
}

// An app such as HealthNet does this with its secret key, without anything that is only for one app.
func TestAccountsThroughTheAPI(t *testing.T) {
	c := setup(t)
	secret, _ := c.newKey(c.app("Server"), "secret", "Server")
	c.want(c.with(secret, "POST", "/accounts", `{"type":"savings"}`), 422, "invalid_account")
	c.want(c.with(secret, "POST", "/accounts", strings.Replace(accountBody("personal", ""), "NGN", "USD", 1)), 422, "currency_not_approved")
	c.want(c.with(secret, "POST", "/accounts", accountBody("treasury", "")), 403, "forbidden")
	key := testdb.Key()
	made := c.with(secret, "POST", "/accounts", accountBody("personal", `,"reference":"patient-7"`), "Idempotency-Key", key)
	c.want(made, 201, "")
	c.want(c.with(secret, "POST", "/accounts", accountBody("personal", `,"reference":"patient-7"`), "Idempotency-Key", key), 200, "")
	ada, doctor := made.Body["id"].(string), c.financialAccount("business", "")
	bank := c.financialAccount("settlement", `,"institution":"Test Bank","holds":"customer"`)
	c.want(c.with(secret, "POST", "/account-moves/simulate-funding", moveBody(bank, ada, "5000")), 403, "forbidden")
	c.want(c.do("sandbox_operator", "POST", "/account-moves/simulate-funding", moveBody(bank, ada, "5000")), 201, "")
	c.want(c.with(secret, "POST", "/account-moves", moveBody(ada, ada, "1")), 422, "invalid_account_move")
	c.want(c.with(secret, "POST", "/account-moves", moveBody(ada, "11111111-1111-4111-8111-111111111111", "1")), 404, "account_not_found")
	c.want(c.with(secret, "POST", "/account-moves", moveBody(ada, doctor, "5001")), 409, "not_enough_available")
	c.want(c.with(secret, "POST", "/account-moves", moveBody(ada, bank, "1")), 409, "accounts_do_not_mix")
	done := c.with(secret, "POST", "/account-moves", moveBody(ada, doctor, "2000"))
	c.want(done, 201, "")
	if done.Body["state"] != "succeeded" || done.Body["entry_id"] == nil {
		t.Fatal(done.Body)
	}
	c.want(c.with(secret, "POST", "/accounts/"+ada+"/close", `{"reason":"Left"}`), 409, "account_not_empty")
	frozen := c.with(secret, "POST", "/accounts/"+ada+"/freeze", `{"reason":"Lost phone"}`)
	c.want(frozen, 200, "")
	if frozen.Body["state"] != "frozen" || frozen.Body["balance_minor"] != "3000" || frozen.Body["available_minor"] != "0" {
		t.Fatal(frozen.Body)
	}
	c.want(c.with(secret, "POST", "/accounts/"+ada+"/freeze", `{"reason":"Again"}`), 409, "account_frozen")
	c.want(c.with(secret, "POST", "/account-moves", moveBody(ada, doctor, "1")), 409, "account_frozen")
	ask := c.with(secret, "POST", "/accounts/"+ada+"/unfreeze", `{"reason":"Found it"}`)
	c.want(ask, 200, "")
	if ask.Body["state"] != "frozen" || ask.Body["waiting"] == nil {
		t.Fatal(ask.Body)
	}
	for path, total := range map[string]float64{"/accounts": 3, "/accounts?type=personal&currency=NGN&reference=patient-7": 1, "/accounts?account_state=closed": 0, "/account-moves?account=" + ada: 2,
		"/account-changes?account=" + ada: 3, "/account-changes?decision=approval_pending": 1, "/ledger/entries?entry=account_transfer": 1} {
		r := c.with(secret, "GET", path, "")
		c.want(r, 200, "")
		if r.Body["total"] != total {
			t.Errorf("%s: %v", path, r.Body)
		}
	}
	c.want(c.do("auditor", "GET", "/accounts?type=savings", ""), 400, "invalid_filter")
	p := c.do("auditor", "GET", "/account-positions", "").Body["items"].([]any)
	if len(p) != 1 || p[0].(map[string]any)["held_minor"] != "5000" || p[0].(map[string]any)["difference_minor"] != "0" {
		t.Fatal(p)
	}
}

func TestAccountRolePermissions(t *testing.T) {
	c := setup(t)
	text := func(s string) func() string { return func() string { return s } }
	var pool, float string
	accountOf := func(typ, rest string) func() string {
		return func() string { return "/accounts/" + c.financialAccount(typ, "") + rest }
	}
	// frozen gives an account that waits to be let go, or its change.
	frozen := func(ask bool) string {
		id := c.financialAccount("personal", "")
		c.want(c.do("checker", "POST", "/accounts/"+id+"/freeze", `{"reason":"x"}`), 200, "")
		if !ask {
			return "/accounts/" + id
		}
		return "/account-changes/" + c.do("maker", "POST", "/accounts/"+id+"/unfreeze", `{"reason":"x"}`).Body["waiting"].(map[string]any)["id"].(string)
	}
	funded := func() string {
		if pool == "" {
			pool, float = c.financialAccount("settlement", `,"institution":"Test Bank","holds":"customer"`), c.financialAccount("agent", "")
			c.want(c.do("owner", "POST", "/account-moves/simulate-funding", moveBody(pool, float, "1000")), 201, "")
		}
		return float
	}
	transfer := func() string { return moveBody(funded(), c.financialAccount("personal", ""), "1") }
	oneMove := func(rest string) func() string {
		return func() string {
			r := c.do("maker", "POST", "/account-moves", transfer())
			c.want(r, 201, "")
			return "/account-moves/" + r.Body["id"].(string) + rest
		}
	}
	c.everyRole([]access{
		{"GET", text("/currencies"), text(""), 200, testdb.Roles},
		{"GET", text("/accounts"), text(""), 200, testdb.Roles},
		{"POST", text("/accounts"), text(accountBody("personal", "")), 201, []string{"owner", "maker"}},
		{"GET", accountOf("personal", ""), text(""), 200, testdb.Roles},
		{"POST", accountOf("personal", "/freeze"), text(`{"reason":"ok"}`), 200, []string{"owner", "maker", "checker"}},
		{"POST", accountOf("personal", "/close"), text(`{"reason":"ok"}`), 200, []string{"owner", "maker"}},
		{"POST", func() string { return frozen(false) + "/unfreeze" }, text(`{"reason":"ok"}`), 200, []string{"owner", "maker"}},
		{"GET", text("/account-changes"), text(""), 200, testdb.Roles},
		{"POST", func() string { return frozen(true) + "/approve" }, text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", func() string { return frozen(true) + "/reject" }, text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"GET", text("/account-positions"), text(""), 200, testdb.Roles},
		{"GET", text("/account-moves"), text(""), 200, testdb.Roles},
		{"POST", text("/account-moves"), transfer, 201, []string{"owner", "maker"}},
		{"POST", text("/account-moves/simulate-funding"), func() string { return moveBody(pool, funded(), "1") }, 201, []string{"owner", "sandbox_operator"}},
		{"POST", oneMove("/approve"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", oneMove("/reject"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
	})
}
