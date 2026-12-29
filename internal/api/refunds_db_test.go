package api_test

import (
	"fmt"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// A shop's server asks for a refund of a checkout payment; a person decides; the webhook says which order it was and why.
func TestRefundWebhooks(t *testing.T) {
	c := setup(t)
	app := c.app("Bookings")
	secret, _ := c.newKey(app, "secret", "Server")
	customer := c.customer()
	r := c.with(secret, "POST", "/checkout-sessions", fmt.Sprintf(`{"amount_minor":250000,"return_url":"https://shop.example/done","reference":"BOOKING-%s","customer_id":"%s"}`, testdb.Key(), customer), "Idempotency-Key", testdb.Key())
	c.want(r, 201, "")
	payment, order := r.Body["payment_id"].(string), r.Body["reference"].(string)
	token := r.Body["url"].(string)[len(checkoutOrigin+"/pay/"):]
	c.want(c.pay(token, "email", `{"email":"buyer@example.com"}`), 200, "")
	c.state(c.pay(token, "card", card("4111111111111111")), "paid")

	for _, x := range []struct{ decision, event, typ, status string }{
		{"approve", "intent.succeeded", "refund.succeeded", "succeeded"},
		{"reject", "intent.rejected", "refund.failed", "failed"},
	} {
		asked := c.with(secret, "POST", "/intents", `{"kind":"refund","amount_minor":1000,"currency":"NGN","payment_id":"`+payment+`","reason":"Appointment cancelled"}`, "Idempotency-Key", testdb.Key())
		c.want(asked, 201, "")
		id := asked.Body["id"].(string)
		c.want(c.do("checker", "POST", "/intents/"+id+"/"+x.decision, `{"reason":"Checked with the customer"}`), 200, "")
		if x.decision == "approve" {
			testdb.Execute(t, c.ID, id)
		}
		typ, data := c.hook(id, x.event)
		if typ != x.typ || data["object"] != "refund" || data["id"] != id || data["status"] != x.status || data["amount_minor"] != float64(1000) ||
			data["payment_id"] != payment || data["payment_reference"] != order || data["application_id"] != app || data["customer_id"] != customer ||
			data["reason"] != "Appointment cancelled" || data["decision_reason"] != "Checked with the customer" {
			t.Fatal(typ, data)
		}
	}
	// A payment's own webhook is unchanged, with nothing to decide.
	if typ, data := c.hook(payment, "intent.sandbox_confirmed"); typ != "payment.succeeded" || data["payment_reference"] != nil || data["decision_reason"] != nil || data["application_id"] != app {
		t.Fatal(typ, data)
	}
	// A rejected payout says why.
	id := c.payoutID()
	c.want(c.do("checker", "POST", "/intents/"+id+"/reject", `{"reason":"Wrong account"}`), 200, "")
	if typ, data := c.hook(id, "intent.rejected"); typ != "payout.failed" || data["decision_reason"] != "Wrong account" {
		t.Fatal(typ, data)
	}
}

func TestPaymentsShowTheCustomerEmail(t *testing.T) {
	c := setup(t)
	secret, _ := c.newKey(c.app("Bookings"), "secret", "Server")
	customer := c.customer()
	r := c.with(secret, "POST", "/checkout-sessions", fmt.Sprintf(`{"amount_minor":250000,"return_url":"https://shop.example/done","customer_id":"%s"}`, customer), "Idempotency-Key", testdb.Key())
	c.want(r, 201, "")
	payment := r.Body["payment_id"].(string)
	token := r.Body["url"].(string)[len(checkoutOrigin+"/pay/"):]
	c.want(c.pay(token, "email", `{"email":"Buyer@Example.com"}`), 200, "")
	c.state(c.pay(token, "card", card("4111111111111111")), "paid")
	if got := c.do("auditor", "GET", "/intents/"+payment, ""); got.Body["customer_email"] != "Buyer@Example.com" {
		t.Fatal("the checkout's email", got.Body)
	}
	refund := c.with(secret, "POST", "/intents", `{"kind":"refund","amount_minor":1000,"currency":"NGN","payment_id":"`+payment+`"}`, "Idempotency-Key", testdb.Key())
	c.want(refund, 201, "")
	if refund.Body["customer_email"] != "Buyer@Example.com" {
		t.Fatal("a refund has its payment's", refund.Body)
	}
	found := c.do("auditor", "GET", "/intents?kind=payment&q=buyer@example", "")
	if items := found.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != payment {
		t.Fatal("found by email", found.Body)
	}
	// A payment with no checkout of its own (here a plain one for the same customer) shows the customer's latest.
	plain := c.with(secret, "POST", "/intents", fmt.Sprintf(`{"kind":"payment","amount_minor":500,"currency":"NGN","reference":"%s","customer_id":"%s"}`, testdb.Key(), customer), "Idempotency-Key", testdb.Key())
	c.want(plain, 201, "")
	if plain.Body["customer_email"] != "Buyer@Example.com" {
		t.Fatal("the customer's latest", plain.Body)
	}
	other := c.with(secret, "POST", "/intents", fmt.Sprintf(`{"kind":"payment","amount_minor":500,"currency":"NGN","reference":"%s"}`, testdb.Key()), "Idempotency-Key", testdb.Key())
	c.want(other, 201, "")
	if _, has := other.Body["customer_email"]; has {
		t.Fatal("no customer, no email", other.Body)
	}
}
