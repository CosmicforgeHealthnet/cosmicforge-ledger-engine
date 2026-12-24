package api_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// A shop keeps its own data with a checkout, gets it back and in webhooks, and finds the session by its reference.
func TestCheckoutMetadata(t *testing.T) {
	c := setup(t)
	reference := "ORDER-" + testdb.Key()
	token, made := c.session(fmt.Sprintf(`{"amount_minor":250000,"return_url":"https://shop.example/done","reference":"%s",
 "customer":{"email":"buyer@example.com"},"metadata":{"type":"booking","booking_id":42,"tags":["a","b"]}}`, reference))
	meta, ok := made["metadata"].(map[string]any)
	if !ok || meta["type"] != "booking" || meta["booking_id"] != float64(42) {
		t.Fatal(made)
	}
	view := c.pay(token, "", "")
	if _, shown := view.Body["metadata"]; shown || strings.Contains(fmt.Sprint(view.Body), "booking") {
		t.Fatal("the customer never sees it", view.Body)
	}
	c.state(c.pay(token, "card", card("4111111111111111")), "paid")

	found := c.do("auditor", "GET", "/checkout-sessions?reference="+reference, "")
	c.want(found, 200, "")
	items := found.Body["items"].([]any)
	if found.Body["total"] != float64(1) || len(items) != 1 || items[0].(map[string]any)["id"] != made["id"] || items[0].(map[string]any)["state"] != "paid" {
		t.Fatal(found.Body)
	}
	if none := c.do("auditor", "GET", "/checkout-sessions?reference=NOPE-"+testdb.Key(), ""); none.Body["total"] != float64(0) {
		t.Fatal(none.Body)
	}
	c.want(c.do("auditor", "GET", "/checkout-sessions?state=paid", ""), 400, "invalid_filter")

	payment := made["payment_id"].(string)
	for _, x := range [][2]string{{made["id"].(string), "checkout.paid"}, {payment, "intent.sandbox_confirmed"}} {
		_, data := c.hook(x[0], x[1])
		if m, _ := data["metadata"].(map[string]any); m["booking_id"] != float64(42) {
			t.Fatal(x, data)
		}
	}
	refund := c.do("maker", "POST", "/intents", refundBody(payment, "1000"))
	c.want(refund, 201, "")
	c.want(c.do("checker", "POST", "/intents/"+refund.Body["id"].(string)+"/approve", `{"reason":"ok"}`), 200, "")
	if _, data := c.hook(refund.Body["id"].(string), "intent.approved"); data["metadata"].(map[string]any)["type"] != "booking" {
		t.Fatal(data)
	}

	// Without metadata there is none; it is a JSON object of at most 4 KB.
	_, plain := c.session(plainSession)
	if _, has := plain["metadata"]; has {
		t.Fatal(plain)
	}
	for _, bad := range []string{`["x"]`, `"x"`, `{"big":"` + strings.Repeat("x", 4100) + `"}`} {
		c.want(c.do("maker", "POST", "/checkout-sessions", `{"amount_minor":100,"return_url":"https://shop.example","metadata":`+bad+`}`), 422, "invalid_request")
	}
	// The database accepts only an object.
	if _, e := c.scoped("update cufs.checkout_sessions set metadata='[1]' where tenant_id=$1", c.ID); e == nil {
		t.Fatal("metadata must be an object")
	}
}

// A shop's server adds its own customers, to save their cards; it still cannot add applications.
func TestKeyAddsCustomers(t *testing.T) {
	c := setup(t)
	secret, _ := c.newKey(c.app("Bookings"), "secret", "Server")
	made := c.with(secret, "POST", "/customers", `{"value":"user:42"}`)
	c.want(made, 201, "")
	c.want(c.with(secret, "POST", "/customers", `{"value":"user:42"}`), 409, "conflict")
	if found := c.with(secret, "GET", "/customers?q=user:42", ""); found.Body["total"] != float64(1) {
		t.Fatal(found.Body)
	}
	c.want(c.with(secret, "POST", "/applications", `{"value":"Other"}`), 403, "forbidden")
	for _, role := range []string{"maker", "checker", "auditor", "sandbox_operator"} {
		c.want(c.do(role, "POST", "/customers", `{"value":"x"}`), 403, "forbidden")
	}
}
