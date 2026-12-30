package api_test

import (
	"encoding/csv"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestTheLedgerThroughTheAPI(t *testing.T) {
	c := setup(t)
	pay := testdb.Fund(t, testdb.Migrator(t), c.ID, 10_000)
	doctor := c.recipient()
	secret, _ := c.newKey(c.app("Clinic"), "secret", "Server")
	path, key := "/intents/"+pay+"/splits", testdb.Key()
	in := fmt.Sprintf(`{"shares":[{"to":"recipient","recipient_id":"%s","amount_minor":8500},{"to":"reserve","amount_minor":500}]}`, doctor)
	c.want(c.do("maker", "POST", path, `{"shares":[]}`), 422, "invalid_shares")
	c.want(c.do("checker", "POST", path, in), 403, "forbidden")
	made := c.with(secret, "POST", path, in, "Idempotency-Key", key)
	c.want(made, 201, "")
	if made.Body["amount_minor"] != float64(9000) || len(made.Body["shares"].([]any)) != 2 {
		t.Fatal(made.Body)
	}
	again := c.with(secret, "POST", path, in, "Idempotency-Key", key)
	c.want(again, 200, "")
	if again.Body["id"] != made.Body["id"] || again.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal(again.Body)
	}
	c.want(c.with(secret, "POST", path, in), 409, "shares_exceed_payment")
	c.want(c.do("auditor", "GET", path, ""), 200, "")
	has := c.do("auditor", "GET", "/recipients/"+doctor+"/balance", "")
	c.want(has, 200, "")
	if has.Body["available_minor"] != "8500" {
		t.Fatal(has.Body)
	}
	// The doctor is paid from the share.
	body := strings.Replace(payoutBody(doctor, 8500), `{`, `{"from_shares":true,`, 1)
	out := c.with(secret, "POST", "/payouts", body)
	c.want(out, 201, "")
	if out.Body["from_shares"] != true {
		t.Fatal(out.Body)
	}
	c.want(c.with(secret, "POST", "/payouts", body), 409, "not_enough_available") // the first one holds the whole share

	// A correction is asked for by a person and approved by another one.
	ask := `{"kind":"release_reserve","amount_minor":500,"reason":"Not needed"}`
	c.want(c.with(secret, "POST", "/ledger/requests", ask), 403, "forbidden")
	c.want(c.do("maker", "POST", "/ledger/requests", `{"kind":"gift","amount_minor":500,"reason":"x"}`), 422, "invalid_ledger_request")
	q := c.do("maker", "POST", "/ledger/requests", ask)
	c.want(q, 201, "")
	decide := "/ledger/requests/" + q.Body["id"].(string)
	c.want(c.do("maker", "POST", decide+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	c.want(c.do("checker", "POST", decide+"/approve", `{"reason":"ok"}`), 200, "")
	c.want(c.do("maker", "POST", "/ledger/requests", fmt.Sprintf(`{"kind":"reversal","entry_id":"%s","reason":"x"}`, made.Body["id"])), 409, "not_enough_available")
	c.want(c.do("auditor", "GET", "/ledger/requests?decision=approved", ""), 200, "")
	c.want(c.do("auditor", "GET", "/ledger/requests?decision=maybe", ""), 400, "invalid_filter")

	accounts := c.do("auditor", "GET", "/ledger/accounts", "")
	c.want(accounts, 200, "")
	if len(accounts.Body["items"].([]any)) != 4 {
		t.Fatal(accounts.Body)
	}
	entries := c.do("auditor", "GET", "/ledger/entries?entry=split", "")
	c.want(entries, 200, "")
	if entries.Body["total"] != float64(1) {
		t.Fatal(entries.Body)
	}
	// The last day that can be closed: Lagos is an hour ahead, and a day stays open ten minutes longer.
	yesterday := time.Now().UTC().Add(50*time.Minute).AddDate(0, 0, -1).Format(time.DateOnly)
	c.want(c.do("owner", "POST", "/ledger/periods", `{"to":"soon"}`), 422, "invalid_day")
	c.want(c.do("maker", "POST", "/ledger/periods", `{"to":"`+yesterday+`"}`), 403, "forbidden")
	c.want(c.do("owner", "POST", "/ledger/periods", `{"to":"`+yesterday+`"}`), 201, "")
	c.want(c.do("owner", "POST", "/ledger/periods", `{"to":"`+yesterday+`"}`), 409, "cannot_close")
	c.want(c.do("auditor", "GET", "/ledger/periods", ""), 200, "")

	c.want(c.do("auditor", "GET", "/ledger/export", ""), 400, "invalid_filter")
	r := httptest.NewRequest("GET", "/v1/merchants/"+c.ID+"/ledger/export?from="+time.Now().AddDate(0, 0, -20).Format(time.DateOnly)+"&to="+time.Now().AddDate(0, 0, 1).Format(time.DateOnly), nil)
	r.Header.Set("Authorization", "Bearer "+c.Tokens["auditor"])
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	rows, e := csv.NewReader(w.Body).ReadAll()
	if e != nil || w.Code != 200 || len(rows) != 1+2+3+2 || rows[0][0] != "time" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatal(w.Code, rows, e)
	}
}
