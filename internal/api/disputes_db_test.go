package api_test

import (
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

const png = "\x89PNG\r\n\x1a\n test"

func (c client) openDispute() string {
	c.t.Helper()
	pay := testdb.Fund(c.t, testdb.Migrator(c.t), c.ID, 2500)
	r := c.do("sandbox_operator", "POST", "/disputes/simulate-open", disputeBody(pay, "2500"))
	c.want(r, 201, "")
	return "/disputes/" + r.Body["id"].(string)
}
func disputeBody(payment, amount string) string {
	return `{"payment_id":"` + payment + `","amount_minor":` + amount + `,"reason":"duplicate"}`
}

func TestDisputes(t *testing.T) {
	c := setup(t)
	pay := testdb.Fund(t, testdb.Migrator(t), c.ID, 2500)
	open := func(body string) response { return c.do("owner", "POST", "/disputes/simulate-open", body) }
	c.want(open(disputeBody(pay, "2501")), 409, "dispute_exceeds_payment")
	c.want(open(disputeBody("x", "1")), 422, "invalid_dispute")
	c.want(open(disputeBody(pay, "0")), 422, "invalid_dispute")
	c.want(open(strings.Replace(disputeBody(pay, "1"), "duplicate", "bored", 1)), 422, "invalid_dispute")
	c.want(open(disputeBody(c.create("payment"), "1")), 409, "payment_not_disputable")
	made := open(disputeBody(pay, "2500"))
	c.want(made, 201, "")
	c.want(open(disputeBody(pay, "1")), 409, "already_disputed")
	path := "/disputes/" + made.Body["id"].(string)
	c.want(c.do("owner", "POST", path+"/submit", "{}"), 409, "no_evidence")

	send := func(name, kind, body string) response {
		return c.do("maker", "POST", path+"/files/order?name="+url.QueryEscape(name), body, "Content-Type", kind)
	}
	c.want(send("a.pdf", "application/pdf", png), 422, "invalid_file") // not what it says
	c.want(send("a.html", "text/html", "<html></html>"), 422, "invalid_file")
	c.want(send("", "image/png", png), 422, "invalid_file")
	c.want(send("../a.png", "image/png", png), 422, "invalid_file")
	c.want(send("a\r\nb.png", "image/png", png), 422, "invalid_file")
	c.want(send("a.png", "image/png", png+strings.Repeat("x", store.MaxFile)), 413, "file_too_large")
	c.want(c.do("maker", "POST", path+"/files/other?name=a.png", png, "Content-Type", "image/png"), 404, "not_found")
	c.want(send("Reçu ₦.png", "image/png", png+strings.Repeat("x", store.MaxFile-len(png))), 200, "")
	c.want(send("Reçu ₦.png", "image/png", png), 200, "")

	r := httptest.NewRequest("GET", "/v1/merchants/"+c.ID+path+"/files/order", nil)
	r.Header.Set("Authorization", "Bearer "+c.Tokens["auditor"])
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	if h := w.Header(); w.Code != 200 || w.Body.String() != png || h.Get("Content-Type") != "image/png" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment;") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(w.Code, w.Header())
	}
	c.want(c.do("owner", "GET", path+"/files/delivery", ""), 404, "not_found")

	for _, bad := range []string{"", "  ", "a\u0000b", "a\u202eb", strings.Repeat("a", 2001)} {
		c.want(c.do("maker", "POST", path+"/statement", `{"statement":"`+strings.ReplaceAll(bad, "\x00", `\u0000`)+`"}`), 422, "invalid_statement")
	}
	if r := c.do("maker", "POST", path+"/statement", `{"statement":" Sent on Monday.\r\nSigned for. "}`); r.Body["statement"] != "Sent on Monday.\nSigned for." {
		t.Fatal(r)
	}
	for query, want := range map[string]float64{"": 1, "?stage=evidence_required": 1, "?stage=won": 0, "?q=DSP-" + path[10:18]: 1, "?from=2099-01-01": 0} {
		if r := c.do("auditor", "GET", "/disputes"+query, ""); r.Code != 200 || r.Body["total"] != want {
			t.Error(query, r)
		}
	}
	c.want(c.do("owner", "GET", "/disputes?stage=paid", ""), 400, "invalid_filter")
	c.want(c.do("owner", "GET", "/disputes/x", ""), 404, "not_found")
	c.want(c.do("owner", "POST", path+"/simulate-outcome", `{"outcome":"submitted"}`), 422, "invalid_outcome")
	c.want(c.do("owner", "POST", path+"/simulate-outcome", `{"outcome":"won"}`), 409, "dispute_moved")
	c.want(c.do("owner", "POST", path+"/submit", "{}"), 200, "")
	c.want(c.do("owner", "POST", path+"/accept", "{}"), 409, "dispute_moved")
	c.want(c.do("owner", "POST", path+"/simulate-outcome", `{"outcome":"under_review"}`), 200, "")
	done := c.do("owner", "POST", path+"/simulate-outcome", `{"outcome":"won"}`)
	if done.Body["state"] != "won" || done.Body["closed_at"] == nil {
		t.Fatal(done)
	}
	if p := c.do("owner", "GET", "/intents/"+pay, ""); p.Body["dispute_state"] != "won" || p.Body["disputed_minor"] != nil {
		t.Fatal(p)
	}
}

func TestWhoMayAnswerDisputes(t *testing.T) {
	c := setup(t)
	for _, x := range []struct {
		method, action, body string
		allowed              []string
	}{
		{"GET", "", "", testdb.Roles},
		{"POST", "/statement", `{"statement":"ok"}`, []string{"owner", "maker"}},
		{"POST", "/submit", "{}", []string{"owner", "maker"}},
		{"POST", "/accept", "{}", []string{"owner", "checker"}},
		{"POST", "/simulate-outcome", `{"outcome":"lost"}`, []string{"owner", "sandbox_operator"}},
	} {
		for _, role := range testdb.Roles {
			path, code, problem := c.openDispute(), 403, "forbidden"
			c.want(c.do("maker", "POST", path+"/statement", `{"statement":"first"}`), 200, "")
			if slices.Contains(x.allowed, role) {
				code, problem = 200, ""
			}
			c.want(c.do(role, x.method, path+x.action, x.body), code, problem)
		}
	}
	for _, role := range testdb.Roles {
		pay, code, problem := testdb.Fund(t, testdb.Migrator(t), c.ID, 10), 403, "forbidden"
		if role == "owner" || role == "sandbox_operator" {
			code, problem = 201, ""
		}
		c.want(c.do(role, "POST", "/disputes/simulate-open", disputeBody(pay, "10")), code, problem)
		code, problem = 403, "forbidden"
		if role == "owner" || role == "maker" {
			code, problem = 200, ""
		}
		c.want(c.do(role, "POST", c.openDispute()+"/files/order?name=a.png", png, "Content-Type", "image/png"), code, problem)
	}
}
