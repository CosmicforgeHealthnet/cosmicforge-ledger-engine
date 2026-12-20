package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

var bankNumber atomic.Int64

// bankBody is a new account every time. Its bank differs, because a shop sees only four digits.
func bankBody() string {
	n := bankNumber.Add(1)
	return fmt.Sprintf(`{"bank":"Bank %d","account_number":"012345%04d","account_name":"Example Retail Ltd"}`, n%1000, n)
}

// clearBanks rejects what still waits, so that there is room for another account.
func (c client) clearBanks() {
	c.t.Helper()
	list := c.do("owner", "GET", "/settlement-accounts", "").Body
	for _, r := range list["requests"].([]any) {
		if q := r.(map[string]any); q["state"] == "in_review" {
			c.want(c.do("owner", "POST", "/settlement-accounts/requests/"+q["id"].(string)+"/reject", `{"reason":"clear"}`), 200, "")
		}
	}
}
func (c client) askBank() string {
	c.t.Helper()
	c.clearBanks()
	r := c.do("maker", "POST", "/settlement-accounts", bankBody())
	c.want(r, 201, "")
	return r.Body["id"].(string)
}

// approvedBank gives an approved account that is not the default.
func (c client) approvedBank() string {
	c.t.Helper()
	c.clearBanks()
	accounts := func() []any { return c.do("owner", "GET", "/settlement-accounts", "").Body["accounts"].([]any) }
	for len(accounts()) < 2 {
		c.want(c.do("checker", "POST", "/settlement-accounts/requests/"+c.askBank()+"/approve", `{"reason":"ok"}`), 200, "")
	}
	return accounts()[1].(map[string]any)["id"].(string)
}

func TestBankAccountRequests(t *testing.T) {
	c := setup(t)
	const good = `{"bank":"  Example   Bank ","account_number":"0123454821","account_name":"Example Retail Ltd"}`
	for _, x := range []struct{ name, body, problem string }{
		{"short number", strings.Replace(good, "0123454821", "012345482", 1), "invalid_account_number"},
		{"letters", strings.Replace(good, "0123454821", "01234548zz", 1), "invalid_account_number"},
		{"no bank", strings.Replace(good, "  Example   Bank ", " ", 1), "invalid_bank_details"},
		{"number in the name", strings.Replace(good, "Example Retail Ltd", "Ltd 0123-454 821", 1), "invalid_bank_details"},
		{"control character", strings.Replace(good, "Example Retail Ltd", `Ltd\u0007x`, 1), "invalid_bank_details"},
		{"long name", strings.Replace(good, "Example Retail Ltd", strings.Repeat("é", 101), 1), "invalid_bank_details"},
	} {
		if r := c.do("maker", "POST", "/settlement-accounts", x.body); r.Code != 422 || r.Body["code"] != x.problem {
			t.Errorf("%s: %v", x.name, r)
		}
	}
	made := c.do("maker", "POST", "/settlement-accounts", good)
	c.want(made, 201, "")
	if made.Body["bank"] != "Example Bank" || made.Body["last4"] != "4821" || strings.Contains(fmt.Sprint(made.Body), "012345") {
		t.Fatal(made.Body)
	}
	c.want(c.do("owner", "POST", "/settlement-accounts", good), 409, "bank_account_exists")
	path := "/settlement-accounts/requests/" + made.Body["id"].(string)
	c.want(c.do("checker", "POST", path+"/approve", `{"reason":" "}`), 422, "invalid_reason")
	other := client{t, c.h, testdb.NewTenant(t, testdb.Migrator(t))}
	other.want(other.do("owner", "POST", path+"/approve", `{"reason":"ok"}`), 404, "not_found")
	c.want(c.do("checker", "POST", path+"/approve", `{"reason":"ok"}`), 200, "")
	c.want(c.do("owner", "POST", path+"/reject", `{"reason":"no"}`), 409, "conflict")
	c.want(c.do("owner", "POST", "/settlement-accounts/"+made.Body["account_id"].(string)+"/default", "{}"), 409, "conflict")
	c.want(c.do("owner", "POST", "/settlement-accounts/x/default", "{}"), 404, "not_found")
	c.want(c.do("owner", "POST", "/settlement-accounts/requests/x/approve", "{}"), 404, "not_found")
	next := c.approvedBank()
	c.want(c.do("maker", "POST", "/settlement-accounts/"+next+"/default", "{}"), 201, "")
	c.want(c.do("owner", "POST", "/settlement-accounts/"+next+"/default", "{}"), 409, "bank_request_open")
	if b := c.do("owner", "GET", "/balances", ""); b.Code != http.StatusOK {
		t.Fatal(b)
	}
}
func TestBankAccountsPerShop(t *testing.T) {
	c := setup(t)
	for range 10 {
		c.want(c.do("maker", "POST", "/settlement-accounts", bankBody()), 201, "")
	}
	c.want(c.do("maker", "POST", "/settlement-accounts", bankBody()), 409, "too_many_bank_accounts")
}
