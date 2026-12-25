package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

const (
	plainSession = `{"amount_minor":250000,"return_url":"https://shop.example/done?order=7"}`
	emailed      = `{"amount_minor":250000,"return_url":"https://shop.example/done","reference":"REF","description":"Order 7",
 "items":[{"name":"Shoes","quantity":1,"amount_minor":200000},{"name":"Socks","quantity":2,"amount_minor":50000}],"customer":{"email":"buyer@example.com"}}`
)

// withEmail is a session with order lines and the customer's email, under a reference of its own.
func withEmail() string { return strings.Replace(emailed, "REF", "ORDER-"+testdb.Key(), 1) }

func card(number string) string {
	return `{"number":"` + number + `","expiry_month":12,"expiry_year":2030,"cvc":"123","name":"Ada Obi"}`
}

// public is a request from the customer's checkout page. Each shop's customers come from their own network.
func (c client) public(method, path, body string, headers ...string) response {
	c.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if method == "POST" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.18.%d.%d", c.ID[0], c.ID[1]))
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
func (c client) pay(token, step, body string) response {
	c.t.Helper()
	path := "/v1/checkout/" + token
	if step == "" {
		return c.public("GET", path, "")
	}
	return c.public("POST", path+"/"+step, body)
}

// session starts a checkout as the shop's maker and gives the token of its link.
func (c client) session(body string) (string, map[string]any) {
	c.t.Helper()
	r := c.do("maker", "POST", "/checkout-sessions", body)
	c.want(r, 201, "")
	link := r.Body["url"].(string)
	_, token, ok := strings.Cut(link, checkoutOrigin+"/pay/")
	if !ok || !store.ValidCheckoutToken(token) {
		c.t.Fatal(link)
	}
	return token, r.Body
}

// checkoutID starts a session, ready for a bank transfer if asked.
func (c client) checkoutID(transfer bool) string {
	c.t.Helper()
	token, made := c.session(withEmail())
	if transfer {
		c.state(c.pay(token, "transfer", "{}"), "awaiting_transfer")
	}
	return made["id"].(string)
}

// scoped runs a query as the database owner inside the shop.
func (c client) scoped(q string, args ...any) (n int, e error) {
	c.t.Helper()
	e = store.Scoped(context.Background(), testdb.Migrator(c.t), c.ID, func(tx pgx.Tx) error {
		if !strings.HasPrefix(q, "select") {
			_, e := tx.Exec(context.Background(), q, args...)
			return e
		}
		return tx.QueryRow(context.Background(), q, args...).Scan(&n)
	})
	return
}
func (c client) state(r response, want string) {
	c.t.Helper()
	c.want(r, 200, "")
	if r.Body["state"] != want {
		c.t.Fatalf("state %v, want %s: %v", r.Body["state"], want, r.Body)
	}
}

func TestCheckoutByCard(t *testing.T) {
	c := setup(t)
	token, made := c.session(withEmail())
	if made["state"] != "open" || !strings.HasPrefix(made["reference"].(string), "ORDER-") || made["customer_email"] != "buyer@example.com" || len(made["items"].([]any)) != 2 {
		t.Fatal(made)
	}
	id, payment := made["id"].(string), made["payment_id"].(string)
	got := c.do("auditor", "GET", "/checkout-sessions/"+id, "")
	c.want(got, 200, "")
	if got.Body["url"] != made["url"] {
		t.Fatal("the shop can ask for the link again", got.Body)
	}
	c.want(c.do("sandbox_operator", "POST", "/intents/"+payment+"/simulate-confirm", ""), 409, "conflict")
	c.want(c.do("sandbox_operator", "POST", "/intents/"+payment+"/simulate-fail", ""), 409, "conflict")

	view := c.pay(token, "", "")
	c.state(view, "open")
	b := view.Body
	if b["environment"] != "sandbox" || b["merchant"].(map[string]any)["verified"] != false || b["amount_minor"] != float64(250000) ||
		b["customer"].(map[string]any)["email"] != "bu•••@example.com" || len(b["test"].(map[string]any)["cards"].([]any)) != 6 || b["description"] != "Order 7" {
		t.Fatal(b)
	}
	for _, private := range []string{"payment_id", "created_by", "failed_attempts", "receipt_state", "customer_email"} {
		if _, ok := b[private]; ok {
			t.Fatal("the customer sees", private)
		}
	}
	if strings.Contains(fmt.Sprint(b), payment) || strings.Contains(fmt.Sprint(b), "buyer@") {
		t.Fatal("the customer sees the payment or the full address", b)
	}
	c.want(c.pay(token, "email", `{"email":"other@example.com"}`), 409, "wrong_step") // the shop sent it

	paid := c.pay(token, "card", card("4111 1111 1111 1111"))
	c.state(paid, "paid")
	if paid.Body["paid_with"] != "card" || paid.Body["card"].(map[string]any)["last4"] != "1111" || !strings.Contains(paid.Body["return_to"].(string), "status=paid") ||
		!strings.Contains(paid.Body["return_to"].(string), "checkout_session="+id) {
		t.Fatal(paid.Body)
	}
	// Again, from another tab or after going back: the receipt, never a second payment.
	c.state(c.pay(token, "", ""), "paid")
	c.want(c.pay(token, "card", card("4111111111111111")), 409, "already_paid")
	c.want(c.pay(token, "transfer", "{}"), 409, "already_paid")
	c.want(c.pay(token, "cancel", "{}"), 409, "already_paid")
	intent := c.do("auditor", "GET", "/intents/"+payment, "")
	if intent.Body["state"] != "sandbox_confirmed" || intent.Body["channel"] != "card" || intent.Body["fee_minor"] == float64(0) || intent.Body["reference"] != made["reference"] {
		t.Fatal(intent.Body)
	}
	shop := c.do("auditor", "GET", "/checkout-sessions/"+id, "").Body
	if shop["state"] != "paid" || shop["receipt_state"] != "queued" || shop["card_brand"] != "visa" || shop["url"] != nil {
		t.Fatal(shop)
	}
	if list := c.do("auditor", "GET", "/checkout-sessions", "").Body; list["total"] != float64(1) {
		t.Fatal(list)
	}
}

func TestCheckoutBankCodeAndEmail(t *testing.T) {
	c := setup(t)
	token, _ := c.session(plainSession)
	c.want(c.pay(token, "card", card("5555555555554444")), 422, "email_required")
	c.want(c.pay(token, "email", `{"email":"not an email"}`), 422, "invalid_request")
	view := c.pay(token, "email", `{"email":"buyer@example.com"}`)
	c.state(view, "open")
	if view.Body["customer"].(map[string]any)["email"] != "buyer@example.com" {
		t.Fatal("the customer sees what they typed", view.Body)
	}
	c.want(c.pay(token, "authorise", `{"code":"123456"}`), 409, "wrong_step")
	waiting := c.pay(token, "card", card("5555555555554444"))
	c.state(waiting, "authorising")
	if waiting.Body["card"].(map[string]any)["brand"] != "mastercard" {
		t.Fatal(waiting.Body)
	}
	c.want(c.pay(token, "authorise", `{"code":"000000"}`), 422, "bank_code_wrong")
	c.state(c.pay(token, "", ""), "authorising")
	// The customer may go back and choose again, and come back to the bank's code.
	c.state(c.pay(token, "back", "{}"), "open")
	c.state(c.pay(token, "card", card("5555555555554444")), "authorising")
	c.state(c.pay(token, "authorise", `{"code":"123456"}`), "paid")

	declined, _ := c.session(withEmail())
	c.state(c.pay(declined, "card", card("4000000000003006")), "authorising")
	c.want(c.pay(declined, "authorise", `{"code":"123456"}`), 402, "card_declined")
	c.state(c.pay(declined, "", ""), "open")
}

func TestCheckoutBlocksRepeatedFailures(t *testing.T) {
	c := setup(t)
	token, made := c.session(withEmail())
	c.want(c.pay(token, "card", card("4000000000009995")), 402, "card_declined")
	c.want(c.pay(token, "card", card("4242424242424242")), 422, "test_card_required")
	c.want(c.pay(token, "card", card("4111111111111112")), 422, "invalid_card") // a typing mistake is not counted
	c.want(c.pay(token, "card", card("4000000000009995")), 423, "temporarily_blocked")
	view := c.pay(token, "", "")
	c.state(view, "open")
	if view.Body["blocked_until"] == nil {
		t.Fatal(view.Body)
	}
	c.want(c.pay(token, "card", card("4111111111111111")), 423, "temporarily_blocked")
	if n, e := c.scoped(`select count(*) from cufs.audit_events where action='checkout.blocked' and aggregate_id=$1`, made["id"]); e != nil || n != 1 {
		t.Fatal("blocks are recorded", n, e)
	}
	// No card number is kept anywhere, only the last 4 of a test card that was used.
	for _, table := range []string{"checkout_sessions", "audit_events", "outbox", "intents"} {
		if n, e := c.scoped(`select count(*) from cufs.` + table + ` x where strpos(x::text,'424242424242')>0 or strpos(x::text,'400000000000')>0`); e != nil || n != 0 {
			t.Fatal(table, n, e)
		}
	}
	// A bank transfer does not depend on cards.
	c.state(c.pay(token, "transfer", "{}"), "awaiting_transfer")
	if made["failed_attempts"] != float64(0) || c.do("auditor", "GET", "/checkout-sessions/"+made["id"].(string), "").Body["failed_attempts"] != float64(3) {
		t.Fatal(made)
	}
}

func TestCheckoutLimitsPerCardAcrossSessions(t *testing.T) {
	c := setup(t)
	for i := range 10 {
		token, _ := c.session(withEmail())
		if i%2 == 1 {
			c.want(c.pay(token, "card", card("4000000000009995")), 402, "card_declined")
		} else {
			c.want(c.pay(token, "card", card("4000 0000 0000 9995")), 402, "card_declined")
		}
	}
	token, _ := c.session(withEmail())
	c.want(c.pay(token, "card", card("4000000000009995")), 423, "temporarily_blocked")
	c.state(c.pay(token, "card", card("4111111111111111")), "paid") // another card is fine
}

func TestCheckoutByBankTransfer(t *testing.T) {
	c := setup(t)
	send := func(id string, amount int) response {
		t.Helper()
		return c.do("sandbox_operator", "POST", "/checkout-sessions/"+id+"/simulate-transfer", fmt.Sprintf(`{"amount_minor":%d}`, amount))
	}
	start := func() (string, string) {
		t.Helper()
		token, made := c.session(withEmail())
		view := c.pay(token, "transfer", "{}")
		c.state(view, "awaiting_transfer")
		tr := view.Body["transfer"].(map[string]any)
		if len(tr["account_number"].(string)) != 10 || tr["due_minor"] != float64(250000) || tr["bank"] == "" {
			t.Fatal(tr)
		}
		c.state(c.pay(token, "transfer", "{}"), "awaiting_transfer") // asking again gives the same account
		return token, made["id"].(string)
	}
	// Exact amount.
	token, id := start()
	c.want(send(id, 250000), 200, "")
	paid := c.pay(token, "", "")
	c.state(paid, "paid")
	if paid.Body["paid_with"] != "bank_transfer" || paid.Body["returned_minor"] != float64(0) {
		t.Fatal(paid.Body)
	}
	// Too little, then the rest.
	token, id = start()
	c.want(send(id, 100000), 200, "")
	part := c.pay(token, "", "")
	c.state(part, "awaiting_transfer")
	if tr := part.Body["transfer"].(map[string]any); tr["due_minor"] != float64(150000) || tr["received_minor"] != float64(100000) {
		t.Fatal(tr)
	}
	c.want(c.pay(token, "back", "{}"), 409, "wrong_step") // money is on its way
	c.want(send(id, 150000), 200, "")
	c.state(c.pay(token, "", ""), "paid")
	// Too much: paid, and the extra goes back.
	token, id = start()
	if r := send(id, 300000); r.Body["state"] != "paid" || r.Body["returned_minor"] != float64(50000) {
		t.Fatal(r.Body)
	}
	// Too late: all of it goes back.
	token, id = start()
	c.state(c.pay(token, "cancel", "{}"), "cancelled")
	if r := send(id, 250000); r.Body["state"] != "cancelled" || r.Body["returned_minor"] != float64(250000) {
		t.Fatal(r.Body)
	}
	// Too little in time: returned when the session ends.
	token, id = start()
	c.want(send(id, 1000), 200, "")
	if _, e := c.scoped(`update cufs.checkout_sessions set expires_at=now()-interval '1 second' where id=$1`, id); e != nil {
		t.Fatal(e)
	}
	ended := c.pay(token, "", "")
	c.state(ended, "expired")
	if ended.Body["returned_minor"] != float64(1000) {
		t.Fatal(ended.Body)
	}
	// Going back before any money: the customer may pay by card instead.
	token, id = start()
	c.state(c.pay(token, "back", "{}"), "open")
	c.state(c.pay(token, "card", card("4111111111111111")), "paid")
	if r := send(id, 250000); r.Body["returned_minor"] != float64(250000) {
		t.Fatal("money to a closed account goes back", r.Body)
	}
	// The page's own button: the pretend bank sends what is still due.
	token, id = start()
	c.want(c.pay(token, "simulate-transfer", "{}"), 200, "")
	if r := c.pay(token, "", ""); r.Body["state"] != "paid" || r.Body["paid_with"] != "bank_transfer" || r.Body["returned_minor"] != float64(0) {
		t.Fatal(r.Body)
	}
	c.want(c.pay(token, "simulate-transfer", "{}"), 409, "already_paid")
	token, id = start()
	c.want(send(id, 100000), 200, "")
	if r := c.pay(token, "simulate-transfer", "{}"); r.Body["state"] != "paid" || r.Body["returned_minor"] != float64(0) {
		t.Fatal("only the rest is sent", r.Body)
	}
	token, _ = c.session(withEmail())
	c.want(c.pay(token, "simulate-transfer", "{}"), 409, "wrong_step") // no account given yet
	c.state(c.pay(token, "cancel", "{}"), "cancelled")
	c.want(c.pay(token, "simulate-transfer", "{}"), 410, "checkout_closed")
	fresh := c.do("maker", "POST", "/checkout-sessions", plainSession)
	c.want(send(fresh.Body["id"].(string), 1000), 409, "wrong_step") // no account given yet
	c.want(send(fresh.Body["id"].(string), 0), 422, "invalid_request")
}

func TestCheckoutEnds(t *testing.T) {
	c := setup(t)
	token, made := c.session(withEmail())
	id, payment := made["id"].(string), made["payment_id"].(string)
	if _, e := c.scoped(`update cufs.checkout_sessions set expires_at=now()-interval '1 second' where id=$1`, id); e != nil {
		t.Fatal(e)
	}
	if got := c.do("auditor", "GET", "/checkout-sessions/"+id, "").Body; got["state"] != "expired" || got["url"] != nil {
		t.Fatal("past its time it is shown as expired", got)
	}
	ended := c.pay(token, "", "")
	c.state(ended, "expired")
	if !strings.Contains(ended.Body["return_to"].(string), "status=expired") {
		t.Fatal(ended.Body)
	}
	c.want(c.pay(token, "card", card("4111111111111111")), 410, "checkout_closed")
	if c.do("auditor", "GET", "/intents/"+payment, "").Body["state"] != "sandbox_failed" {
		t.Fatal("the payment of an ended session failed")
	}
	// The shop can stop a session, and the customer can leave one.
	token, made = c.session(withEmail())
	c.want(c.do("auditor", "POST", "/checkout-sessions/"+made["id"].(string)+"/cancel", "{}"), 403, "forbidden")
	c.state(c.do("maker", "POST", "/checkout-sessions/"+made["id"].(string)+"/cancel", "{}"), "cancelled")
	c.state(c.do("maker", "POST", "/checkout-sessions/"+made["id"].(string)+"/cancel", "{}"), "cancelled")
	c.want(c.pay(token, "card", card("4111111111111111")), 410, "checkout_closed")
	token, _ = c.session(withEmail())
	c.state(c.pay(token, "cancel", "{}"), "cancelled")
	c.state(c.pay(token, "cancel", "{}"), "cancelled")
	c.want(c.pay(token, "back", "{}"), 410, "checkout_closed")
}

func TestCheckoutRequestsAreChecked(t *testing.T) {
	c := setup(t)
	key := testdb.Key()
	first := c.do("maker", "POST", "/checkout-sessions", plainSession, "Idempotency-Key", key)
	c.want(first, 201, "")
	again := c.do("maker", "POST", "/checkout-sessions", plainSession, "Idempotency-Key", key)
	c.want(again, 200, "")
	if again.Body["id"] != first.Body["id"] || again.Body["url"] != first.Body["url"] || again.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal("a repeated request gives the same session and link", again.Body)
	}
	c.want(c.do("maker", "POST", "/checkout-sessions", withEmail(), "Idempotency-Key", key), 409, "conflict")
	c.want(c.do("maker", "POST", "/checkout-sessions", plainSession, "Idempotency-Key", ""), 400, "invalid_idempotency_key")
	for _, in := range []string{`{"amount_minor":0,"return_url":"https://shop.example"}`, `{"amount_minor":100,"return_url":"http://shop.example"}`,
		`{"amount_minor":100,"return_url":"https://shop.example","methods":["ussd"]}`, `{"amount_minor":100,"return_url":"https://shop.example","expires_in_minutes":2000}`,
		`{"amount_minor":100,"return_url":"https://shop.example","items":[{"name":"x","quantity":1,"amount_minor":99}]}`} {
		c.want(c.do("maker", "POST", "/checkout-sessions", in), 422, "invalid_request")
	}
	c.want(c.do("maker", "POST", "/checkout-sessions", `{"amount_minor":100,"return_url":"https://shop.example","card":"4111"}`), 400, "invalid_json")
	c.want(c.do("maker", "POST", "/checkout-sessions", `{"amount_minor":100,"return_url":"https://shop.example","application_id":"00000000-0000-4000-8000-000000000000"}`), 404, "not_found")
	ref := `{"amount_minor":100,"return_url":"https://shop.example","reference":"SAME-REF"}`
	c.do("maker", "POST", "/checkout-sessions", ref)
	c.want(c.do("maker", "POST", "/checkout-sessions", ref), 409, "conflict")
	for _, role := range []string{"checker", "developer", "auditor", "sandbox_operator"} {
		c.want(c.do(role, "POST", "/checkout-sessions", plainSession), 403, "forbidden")
	}
	c.want(c.do("maker", "POST", "/checkout-sessions/"+first.Body["id"].(string)+"/simulate-transfer", `{"amount_minor":1}`), 403, "forbidden")

	// Links only open their own session, and nothing in another shop.
	other := setup(t)
	other.want(other.do("auditor", "GET", "/checkout-sessions/"+first.Body["id"].(string), ""), 404, "not_found")
	for _, bad := range []string{"cs_test_" + strings.Repeat("A", 52), "cs_test_short", strings.Repeat("A", 60)} {
		c.want(c.pay(bad, "", ""), 404, "not_found")
	}
}

func TestCheckoutFromAShopsServer(t *testing.T) {
	c := setup(t)
	app := c.app("Online store")
	secret, _ := c.newKey(app, "secret", "Server")
	r := c.with(secret, "POST", "/checkout-sessions", plainSession, "Idempotency-Key", testdb.Key())
	c.want(r, 201, "")
	if r.Body["application_id"] != app {
		t.Fatal("a key's session is its application's", r.Body)
	}
	other := c.app("Mobile app")
	c.want(c.with(secret, "POST", "/checkout-sessions", `{"amount_minor":100,"return_url":"https://shop.example","application_id":"`+other+`"}`, "Idempotency-Key", testdb.Key()), 403, "forbidden")
	c.want(c.with(secret, "POST", "/checkout-sessions/"+r.Body["id"].(string)+"/simulate-transfer", `{"amount_minor":1}`), 403, "forbidden")
	pay := c.with(secret, "POST", "/intents", body("payment"), "Idempotency-Key", testdb.Key())
	if pay.Body["application_id"] != app {
		t.Fatal("a key's payment is its application's", pay.Body)
	}
	c.want(c.with(secret, "GET", "/checkout-sessions/"+r.Body["id"].(string), ""), 200, "")
	// A publishable key opens no session, and a link is no key.
	public, _ := c.newKey(app, "publishable", "Checkout")
	c.want(c.with(public, "POST", "/checkout-sessions", plainSession, "Idempotency-Key", testdb.Key()), 403, "publishable_key")
	token := strings.TrimPrefix(r.Body["url"].(string), checkoutOrigin+"/pay/")
	c.want(c.with(token, "GET", "/checkout-sessions", ""), 401, "unauthenticated")
}

func TestCheckoutPageOrigin(t *testing.T) {
	c := setup(t)
	token, _ := c.session(withEmail())
	r := c.pay(token, "", "")
	c.want(r, 200, "")
	page := c.public("GET", "/v1/checkout/"+token, "", "Origin", checkoutOrigin)
	c.want(page, 200, "")
	if page.Header.Get("Access-Control-Allow-Origin") != checkoutOrigin || page.Header.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("the page is allowed, without cookies", page.Header)
	}
	if page.Header.Get("X-Frame-Options") != "DENY" || page.Header.Get("Cache-Control") != "no-store" {
		t.Fatal(page.Header)
	}
	// The checkout's origin can never reach the shop's side.
	c.want(c.do("owner", "GET", "/checkout-sessions", "", "Origin", checkoutOrigin), 403, "origin_not_allowed")
	c.want(c.public("GET", "/v1/checkout/"+token, "", "Origin", "https://evil.example"), 403, "origin_not_allowed")
}
