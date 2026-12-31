package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/api"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/ratelimit"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

const origin = "http://localhost:4200"
const checkoutOrigin = "http://localhost:4300"

type client struct {
	t *testing.T
	h http.Handler
	testdb.Tenant
}
type response struct {
	Code   int
	Header http.Header
	Body   map[string]any
}

func setup(t *testing.T) client {
	t.Helper()
	pool := testdb.API(t)
	// Each test counts for itself, so tries with a card in one test never use up another's. The key is the one that the worker's
	// tests use too: they run on the same database afterwards.
	limit, e := ratelimit.New(testdb.Env(t, "TEST_REDIS_URL"), "cufs:test:"+testdb.Key())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = limit.Client.Close() })
	s := api.Service{
		Finance: testdb.Financial(t, pool), Auth: identity.Local{Directory: store.Directory{Pool: pool}}, Limit: limit,
		Accounts: store.Accounts{Steps: testdb.Steps()}, CheckoutOrigin: checkoutOrigin,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: &telemetry.Metrics{}, Origin: origin, Environment: "local",
	}
	return client{t, s.Handler(), testdb.NewTenant(t, testdb.Migrator(t))}
}

// do sends a request as role; headers are key, value pairs that override the defaults.
func (c client) do(role, method, path, body string, headers ...string) response {
	c.t.Helper()
	r := httptest.NewRequest(method, "/v1/merchants/"+c.ID+path, strings.NewReader(body))
	if role != "" {
		r.Header.Set("Authorization", "Bearer "+c.Tokens[role])
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", testdb.Key())
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	out := response{Code: w.Code, Header: w.Header()}
	if w.Body.Len() > 0 {
		if e := json.Unmarshal(w.Body.Bytes(), &out.Body); e != nil {
			c.t.Fatal(e)
		}
	}
	return out
}
func (c client) want(r response, code int, problem string) {
	c.t.Helper()
	got, _ := r.Body["code"].(string)
	if r.Code != code || got != problem {
		c.t.Fatalf("got %d %v, want %d %q", r.Code, r.Body, code, problem)
	}
}
func body(kind string) string {
	return `{"kind":"` + kind + `","amount_minor":2500,"currency":"NGN","reference":"` + testdb.Key() + `"}`
}
func refundBody(payment, amount string) string {
	return `{"kind":"refund","amount_minor":` + amount + `,"currency":"NGN","reference":"` + testdb.Key() + `","payment_id":"` + payment + `"}`
}
func (c client) create(kind string) string {
	c.t.Helper()
	in := body(kind)
	if kind == "refund" {
		pay := c.create("payment")
		c.want(c.do("sandbox_operator", "POST", "/intents/"+pay+"/simulate-confirm", ""), 200, "")
		in = refundBody(pay, "2500")
	}
	if kind == "transfer" {
		testdb.Fund(c.t, testdb.Migrator(c.t), c.ID, 5000)
	}
	r := c.do("maker", "POST", "/intents", in)
	c.want(r, 201, "")
	return r.Body["id"].(string)
}

// Every route is tried with every role, so a permission change cannot go unnoticed.
func TestRolePermissions(t *testing.T) {
	c := setup(t)
	text := func(s string) func() string { return func() string { return s } }
	value := func() string { return `{"value":"` + testdb.Key() + `"}` }
	on := func(kind, action string) func() string {
		return func() string { return "/intents/" + c.create(kind) + action }
	}
	// One endpoint for all the tries: a shop may have only ten.
	var hookID string
	oneHook := func(rest string) func() string {
		return func() string {
			if hookID == "" {
				hookID = c.endpoint()
			}
			return "/webhooks/" + hookID + rest
		}
	}
	var cardID string
	oneCard := func(rest string) func() string {
		return func() string {
			if cardID == "" {
				cardID = c.savedCard("4111111111111111")
			}
			return "/cards/" + cardID + rest
		}
	}
	var deliveryID string
	oneDelivery := func() string {
		if deliveryID == "" {
			deliveryID = c.finished(oneHook("")()[len("/webhooks/"):])
		}
		return deliveryID
	}
	// Only one rule of a kind may wait, so each try rejects the one before it.
	approvalRule := func(rest string) func() string {
		return func() string {
			for _, x := range c.do("owner", "GET", "/approval-rules?decision=approval_pending", "").Body["items"].([]any) {
				c.want(c.do("owner", "POST", "/approval-rules/"+x.(map[string]any)["id"].(string)+"/reject", `{"reason":"next"}`), 200, "")
			}
			r := c.do("maker", "POST", "/approval-rules", `{"kind":"refund","levels":[],"reason":"x"}`)
			c.want(r, 201, "")
			return "/approval-rules/" + r.Body["id"].(string) + rest
		}
	}
	// A shop may ask for thirty batches in an hour, so reading uses one.
	var batchTo, readBatch string
	batchBody := func() string {
		if batchTo == "" {
			testdb.Fund(t, testdb.Migrator(t), c.ID, 1000)
			batchTo = c.recipient()
		}
		return `{"reason":"Weekly pay","payouts":[{"recipient_id":"` + batchTo + `","amount_minor":1}]}`
	}
	batch := func(rest string) func() string {
		return func() string {
			if rest == "" && readBatch != "" {
				return readBatch
			}
			r := c.do("maker", "POST", "/payout-batches", batchBody())
			c.want(r, 201, "")
			path := "/payout-batches/" + r.Body["id"].(string)
			if rest == "" {
				readBatch = path
			}
			return path + rest
		}
	}
	c.everyRole([]access{
		{"GET", text("/intents"), text(""), 200, testdb.Roles},
		{"GET", on("payment", ""), text(""), 200, testdb.Roles},
		{"GET", on("payment", "/truth"), text(""), 200, testdb.Roles},
		{"GET", text("/balances"), text(""), 200, testdb.Roles},
		{"GET", text("/applications"), text(""), 200, testdb.Roles},
		{"GET", text("/customers"), text(""), 200, testdb.Roles},
		{"POST", text("/intents"), func() string { return body("payment") }, 201, []string{"owner", "maker"}},
		{"POST", on("refund", "/approve"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", on("refund", "/reject"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", on("refund", "/cancel"), text(`{"reason":"ok"}`), 200, []string{"owner", "maker", "checker"}},
		{"POST", on("refund", "/change"), text(`{"change_reason":"ok","reason":"Other"}`), 201, []string{"owner", "maker"}},
		{"POST", on("payment", "/simulate-confirm"), text(""), 200, []string{"owner", "sandbox_operator"}},
		{"GET", text("/settlement-accounts"), text(""), 200, testdb.Roles},
		{"POST", text("/settlement-accounts"), bankBody, 201, []string{"owner", "maker"}},
		{"POST", func() string { return "/settlement-accounts/" + c.approvedBank() + "/default" }, text("{}"), 201, []string{"owner", "maker"}},
		{"POST", func() string { return "/settlement-accounts/requests/" + c.askBank() + "/approve" }, text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", func() string { return "/settlement-accounts/requests/" + c.askBank() + "/reject" }, text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", text("/applications"), value, 201, []string{"owner", "developer"}},
		{"POST", text("/customers"), value, 201, []string{"owner", "developer"}},
		{"GET", func() string { return "/applications/" + c.app(testdb.Key()) + "/keys" }, text(""), 200, []string{"owner", "developer"}},
		{"POST", func() string { return "/applications/" + c.app(testdb.Key()) + "/keys" }, text(`{"kind":"secret","label":"Server"}`), 201, []string{"owner", "developer"}},
		{"POST", func() string { return c.keyPath() + "/rotate" }, text("{}"), 201, []string{"owner", "developer"}},
		{"POST", func() string { return c.keyPath() + "/revoke" }, text("{}"), 200, []string{"owner", "developer"}},
		{"GET", text("/banks"), text(""), 200, testdb.Roles},
		{"POST", text("/banks/resolve"), text(`{"bank_code":"900001","account_number":"0123456789"}`), 200, []string{"owner", "maker"}},
		{"GET", text("/recipients"), text(""), 200, testdb.Roles},
		{"POST", text("/recipients"), recipientBody, 201, []string{"owner", "maker"}},
		{"GET", func() string { return "/recipients/" + c.recipient() }, text(""), 200, testdb.Roles},
		{"GET", text("/approval-rules"), text(""), 200, testdb.Roles},
		{"POST", approvalRule("/approve"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", approvalRule("/reject"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"GET", text("/mandates"), text(""), 200, testdb.Roles},
		{"POST", text("/mandates"), func() string { return mandateBody("auditor", "ask") }, 201, []string{"owner"}},
		{"GET", text("/payout-batches"), text(""), 200, testdb.Roles},
		{"POST", text("/payout-batches"), batchBody, 201, []string{"owner", "maker"}},
		{"GET", batch(""), text(""), 200, testdb.Roles},
		{"POST", batch("/approve"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", batch("/reject"), text(`{"reason":"ok"}`), 200, []string{"owner", "checker"}},
		{"POST", batch("/cancel"), text(`{"reason":"ok"}`), 200, []string{"owner", "maker", "checker"}},
		{"POST", func() string { return "/recipients/" + c.recipient() + "/disable" }, text("{}"), 200, []string{"owner", "maker"}},
		{"GET", text("/payouts"), text(""), 200, testdb.Roles},
		{"POST", text("/payouts"), c.newPayout, 201, []string{"owner", "maker"}},
		{"GET", func() string { return "/payouts/" + c.payoutID() }, text(""), 200, testdb.Roles},
		{"GET", text("/cards"), text(""), 200, testdb.Roles},
		{"GET", oneCard(""), text(""), 200, testdb.Roles},
		{"POST", oneCard("/charge"), func() string { return charge(100) }, 201, []string{"owner", "maker"}},
		{"POST", oneCard("/remove"), text("{}"), 200, []string{"owner", "maker"}},
		{"GET", text("/sandbox/scenarios"), text(""), 200, testdb.Roles},
		{"POST", text("/sandbox/scenarios/card_declined/run"), text("{}"), 201, []string{"owner", "developer", "sandbox_operator"}},
		{"GET", text("/webhook-deliveries"), text(""), 200, testdb.Roles},
		{"GET", func() string { return "/webhook-deliveries/" + oneDelivery() }, text(""), 200, testdb.Roles},
		{"POST", func() string { return "/webhook-deliveries/" + oneDelivery() + "/retry" }, text("{}"), 202, []string{"owner", "developer"}},
		{"GET", text("/webhooks"), text(""), 200, testdb.Roles},
		{"GET", text("/webhook-events"), text(""), 200, testdb.Roles},
		{"POST", text("/webhooks"), text(hook), 201, []string{"owner", "developer"}},
		{"GET", oneHook(""), text(""), 200, testdb.Roles},
		{"POST", oneHook(""), text(`{"description":"Orders"}`), 200, []string{"owner", "developer"}},
		{"POST", oneHook("/rotate-secret"), text("{}"), 200, []string{"owner", "developer"}},
		{"POST", oneHook("/test"), text("{}"), 202, []string{"owner", "developer"}},
		{"GET", text("/checkout-sessions"), text(""), 200, testdb.Roles},
		{"POST", text("/checkout-sessions"), withEmail, 201, []string{"owner", "maker"}},
		{"GET", func() string { return "/checkout-sessions/" + c.checkoutID(false) }, text(""), 200, testdb.Roles},
		{"POST", func() string { return "/checkout-sessions/" + c.checkoutID(false) + "/cancel" }, text("{}"), 200, []string{"owner", "maker"}},
		{"POST", func() string { return "/checkout-sessions/" + c.checkoutID(true) + "/simulate-transfer" }, text(`{"amount_minor":1000}`), 200, []string{"owner", "sandbox_operator"}},
	})
}

// access says which roles may use a route.
type access struct {
	method     string
	path, body func() string
	success    int
	allowed    []string
}

// everyRole tries every route with every role, and without any.
func (c client) everyRole(routes []access) {
	c.t.Helper()
	for _, x := range routes {
		for _, role := range testdb.Roles {
			path, want := x.path(), 403
			if slices.Contains(x.allowed, role) {
				want = x.success
			}
			if r := c.do(role, x.method, path, x.body()); r.Code != want {
				c.t.Errorf("%s %s as %s: got %d %v, want %d", x.method, path, role, r.Code, r.Body, want)
			}
		}
		c.want(c.do("", x.method, x.path(), x.body()), 401, "unauthenticated")
	}
}
func TestTenantBoundary(t *testing.T) {
	c := setup(t)
	id := c.create("payment")
	other := client{t, c.h, testdb.NewTenant(t, testdb.Migrator(t))}
	other.want(other.do("owner", "GET", "/intents/"+id, ""), 404, "not_found")
	other.want(other.do("sandbox_operator", "POST", "/intents/"+id+"/simulate-confirm", ""), 404, "not_found")
	other.want(other.do("owner", "GET", "/intents", "", "Authorization", "Bearer "+c.Tokens["owner"]), 401, "unauthenticated")
}
func TestPaymentLifecycle(t *testing.T) {
	c := setup(t)
	in, key := body("payment"), testdb.Key()
	first := c.do("maker", "POST", "/intents", in, "Idempotency-Key", key)
	c.want(first, 201, "")
	replay := c.do("maker", "POST", "/intents", in, "Idempotency-Key", key)
	c.want(replay, 200, "")
	if replay.Body["id"] != first.Body["id"] || replay.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal(replay)
	}
	c.want(c.do("maker", "POST", "/intents", body("payment"), "Idempotency-Key", key), 409, "conflict")
	id := first.Body["id"].(string)
	c.want(c.do("sandbox_operator", "POST", "/intents/"+id+"/simulate-confirm", ""), 200, "")
	if b := c.do("owner", "GET", "/balances", ""); b.Body["simulated_payable_minor"] != "2462" {
		t.Fatal(b)
	}
	truth := c.do("owner", "GET", "/intents/"+id+"/truth", "")
	if truth.Body["state"] != "sandbox_confirmed" || truth.Body["financial_finality"] != false || truth.Body["authoritative_for_live_money"] != false {
		t.Fatal(truth)
	}
}

// Telling the shop's server is a part of its own: when it fails, the money is no less there.
func TestDeliveryIsNoProofOfMoney(t *testing.T) {
	c := setup(t)
	hook, id := c.endpoint(), c.paidOne()
	look := func(want string) {
		t.Helper()
		r := c.do("auditor", "GET", "/intents/"+id+"/truth", "")
		c.want(r, 200, "")
		if got := r.Body["delivery"].(map[string]any)["state"]; got != want || r.Body["outcome"] != "succeeded" || fmt.Sprint(r.Body["waiting_for"]) != "[settlement bank_statement]" {
			t.Fatal(got, r.Body)
		}
	}
	send := func(state string, status int) {
		t.Helper()
		c.again(hook, `{"resource_id":"`+id+`"}`, 1)
		look("sending")
		if _, e := c.scoped("select count(*) from cufs.webhook_attempted($1,$2,$3,null,12,$4,null)", c.ID, c.deliveries("")[0].(map[string]any)["id"], status, state); e != nil {
			t.Fatal(e)
		}
		look(state)
	}
	look("none")
	send("failed", 500)
	send("delivered", 200) // the last try counts
	other := client{t, c.h, testdb.NewTenant(t, testdb.Migrator(t))}
	other.want(other.do("owner", "GET", "/intents/"+id+"/truth", ""), 404, "not_found")
}
func TestEmptyReferenceIsMadeBySystem(t *testing.T) {
	c := setup(t)
	key := testdb.Key()
	for _, in := range []string{`{"kind":"payment","amount_minor":2500,"currency":"NGN"}`, `{"kind":"payment","amount_minor":2500,"currency":"NGN","reference":""}`} {
		first := c.do("maker", "POST", "/intents", in, "Idempotency-Key", testdb.Key())
		c.want(first, 201, "")
		want := "PAY-" + strings.ToUpper(strings.ReplaceAll(first.Body["id"].(string), "-", ""))
		if first.Body["reference"] != want {
			t.Fatalf("reference %v, want %s", first.Body["reference"], want)
		}
	}
	in := `{"kind":"payment","amount_minor":2500,"currency":"NGN"}`
	first := c.do("maker", "POST", "/intents", in, "Idempotency-Key", key)
	replay := c.do("maker", "POST", "/intents", in, "Idempotency-Key", key)
	c.want(replay, 200, "")
	if replay.Body["id"] != first.Body["id"] || replay.Body["reference"] != first.Body["reference"] {
		t.Fatal(replay)
	}
	c.want(c.do("maker", "POST", "/intents", `{"kind":"payment","amount_minor":2500,"currency":"NGN","reference":"has space"}`, "Idempotency-Key", testdb.Key()), 422, "invalid_intent")
}
func TestInvalidRequests(t *testing.T) {
	c := setup(t)
	approve := "/intents/" + c.create("refund") + "/approve"
	for _, x := range []struct {
		name, role, method, path, body string
		headers                        []string
		code                           int
		problem                        string
	}{
		{"short key", "maker", "POST", "/intents", body("payment"), []string{"Idempotency-Key", "short"}, 400, "invalid_idempotency_key"},
		{"not json", "maker", "POST", "/intents", body("payment"), []string{"Content-Type", "text/plain"}, 415, "json_required"},
		{"malformed", "maker", "POST", "/intents", `{"kind":`, nil, 400, "invalid_json"},
		{"unknown field", "maker", "POST", "/intents", `{"kind":"payment","state":"approved"}`, nil, 400, "invalid_json"},
		{"decimal amount", "maker", "POST", "/intents", `{"kind":"payment","amount_minor":1.5,"currency":"NGN","reference":"x"}`, nil, 400, "invalid_json"},
		{"zero amount", "maker", "POST", "/intents", `{"kind":"payment","amount_minor":0,"currency":"NGN","reference":"x"}`, nil, 422, "invalid_intent"},
		{"refund without payment", "maker", "POST", "/intents", body("refund"), nil, 422, "invalid_intent"},
		{"too large", "maker", "POST", "/intents", `{"kind":"` + strings.Repeat("x", 65<<10) + `"}`, nil, 413, "body_too_large"},
		{"empty reason", "checker", "POST", approve, `{"reason":" "}`, nil, 422, "invalid_reason"},
		{"empty value", "owner", "POST", "/customers", `{"value":" "}`, nil, 422, "invalid_value"},
		{"bad id", "owner", "GET", "/intents/1", "", nil, 404, "not_found"},
		{"big limit", "owner", "GET", "/intents?limit=101", "", nil, 400, "invalid_pagination"},
		{"unknown query", "owner", "GET", "/intents?sort=x", "", nil, 400, "invalid_filter"},
		{"live mode", "owner", "GET", "/intents", "", []string{"X-Processing-Mode", "live"}, 403, "live_disabled"},
		{"foreign origin", "owner", "GET", "/intents", "", []string{"Origin", "https://evil.example"}, 403, "origin_not_allowed"},
	} {
		t.Run(x.name, func(t *testing.T) {
			c := client{t, c.h, c.Tenant}
			r := c.do(x.role, x.method, x.path, x.body, x.headers...)
			c.want(r, x.code, x.problem)
			if r.Body["request_id"] != r.Header.Get("X-Request-ID") {
				t.Fatal("request id missing")
			}
		})
	}
}
func TestCORSPreflight(t *testing.T) {
	c := setup(t)
	r := c.do("", "OPTIONS", "/intents", "", "Origin", origin)
	if r.Code != 204 || r.Header.Get("Access-Control-Allow-Origin") != origin {
		t.Fatal(r)
	}
}
func TestRateLimitIsPerActor(t *testing.T) {
	c := setup(t)
	limited := 0
	for range 305 {
		if r := c.do("auditor", "GET", "/balances", ""); r.Code != 200 {
			c.want(r, 429, "rate_limited")
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("limit never applied")
	}
	c.want(c.do("owner", "GET", "/balances", ""), 200, "")
}
func TestRefundErrors(t *testing.T) {
	c := setup(t)
	pay := c.create("payment")
	c.want(c.do("maker", "POST", "/intents", refundBody(pay, "1")), 409, "payment_not_refundable")
	c.want(c.do("sandbox_operator", "POST", "/intents/"+pay+"/simulate-confirm", ""), 200, "")
	c.want(c.do("maker", "POST", "/intents", refundBody(pay, "2501")), 409, "refund_exceeds_payment")
	c.want(c.do("maker", "POST", "/intents", refundBody("00000000-0000-4000-8000-000000000000", "1")), 404, "payment_not_found")
	r := c.do("maker", "POST", "/intents", refundBody(pay, "2500"))
	c.want(r, 201, "")
	if r.Body["payment_id"] != pay {
		t.Fatal(r.Body)
	}
}

func TestMyMerchants(t *testing.T) {
	c, other := setup(t), setup(t)
	ask := func(headers ...string) (int, string) {
		r := httptest.NewRequest("GET", "/v1/me/merchants", nil)
		for i := 0; i < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		c.h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	// Both merchants have a member with the local subject "maker"; each token must see only its own.
	code, got := ask("Authorization", "Bearer "+c.Tokens["maker"])
	if code != 200 || strings.TrimSpace(got) != `{"items":[{"merchant_id":"`+c.ID+`","name":"Test merchant","role":"maker"}]}` || strings.Contains(got, other.ID) {
		t.Fatal(code, got)
	}
	for _, h := range [][]string{{}, {"Authorization", "Bearer cf_local_" + strings.Repeat("x", 60)}, {"Authorization", c.Tokens["maker"]}, {"Authorization", "Bearer " + c.Tokens["maker"], "Authorization", "Bearer " + c.Tokens["owner"]}} {
		if code, got = ask(h...); code != 401 {
			t.Fatal(h, code, got)
		}
	}
}
