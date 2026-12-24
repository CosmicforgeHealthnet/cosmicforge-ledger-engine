package api_test

import (
	"fmt"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// customer adds a customer record and gives its id.
func (c client) customer() string {
	c.t.Helper()
	r := c.do("owner", "POST", "/customers", `{"value":"buyer:`+testdb.Key()+`"}`)
	c.want(r, 201, "")
	return r.Body["id"].(string)
}

// saving is a session that offers to keep the card of a customer.
func saving(customer string) string {
	return fmt.Sprintf(`{"amount_minor":5000,"return_url":"https://shop.example/done","customer_id":"%s","save_card":true,"customer":{"email":"buyer@example.com"}}`, customer)
}

func saveCard(number string) string {
	return `{"number":"` + number + `","expiry_month":12,"expiry_year":2030,"cvc":"123","name":"Ada Obi","save_card":true}`
}

// savedCard pays a checkout with the card and keeps it, and gives the saved card's id.
func (c client) savedCard(number string) string {
	c.t.Helper()
	customer := c.customer()
	token, _ := c.session(saving(customer))
	if c.pay(token, "", "").Body["can_save_card"] != true {
		c.t.Fatal("the page offers to keep the card")
	}
	paid := c.pay(token, "card", saveCard(number))
	if paid.Body["state"] == "authorising" {
		paid = c.pay(token, "authorise", `{"code":"123456"}`)
	}
	c.state(paid, "paid")
	if paid.Body["card_saved"] != true {
		c.t.Fatal("the customer sees the card was kept", paid.Body)
	}
	list := c.do("auditor", "GET", "/cards?customer="+customer, "")
	c.want(list, 200, "")
	items := list.Body["items"].([]any)
	if len(items) != 1 {
		c.t.Fatal(list.Body)
	}
	return items[0].(map[string]any)["id"].(string)
}

func charge(amount int64) string {
	return fmt.Sprintf(`{"amount_minor":%d,"currency":"NGN","reference":"%s"}`, amount, testdb.Key())
}

func TestSavedCardIsKeptOnlyWhenChosen(t *testing.T) {
	c := setup(t)
	id := c.savedCard("4111111111111111")
	got := c.do("auditor", "GET", "/cards/"+id, "")
	c.want(got, 200, "")
	b := got.Body
	if b["brand"] != "visa" || b["last4"] != "1111" || b["exp_month"] != float64(12) || b["exp_year"] != float64(2030) || b["state"] != "active" {
		t.Fatal(b)
	}
	for _, private := range []string{"number", "cvc", "later"} {
		if _, ok := b[private]; ok {
			t.Fatal("never shown:", private, b)
		}
	}
	// A card that asks the bank's code is kept once the code is right.
	c.savedCard("5555555555554444")

	// No tick, no card.
	customer := c.customer()
	token, _ := c.session(saving(customer))
	c.state(c.pay(token, "card", card("4111111111111111")), "paid")
	// A session that did not offer it keeps nothing, even if the page asks.
	plain, _ := c.session(fmt.Sprintf(`{"amount_minor":5000,"return_url":"https://shop.example/done","customer_id":"%s","customer":{"email":"buyer@example.com"}}`, customer))
	if c.pay(plain, "", "").Body["can_save_card"] != false {
		t.Fatal("not offered")
	}
	c.state(c.pay(plain, "card", saveCard("4111111111111111")), "paid")
	// A declined card is not kept.
	declined, _ := c.session(saving(customer))
	c.want(c.pay(declined, "card", saveCard("4000000000009995")), 402, "card_declined")
	list := c.do("auditor", "GET", "/cards?customer="+customer, "")
	if list.Body["total"] != float64(0) {
		t.Fatal(list.Body)
	}
	// Offering to keep a card needs a customer record of the shop.
	c.want(c.do("maker", "POST", "/checkout-sessions", `{"amount_minor":5000,"return_url":"https://shop.example/done","save_card":true}`), 422, "invalid_request")
	c.want(c.do("maker", "POST", "/checkout-sessions", saving("00000000-0000-4000-8000-000000000000")), 404, "not_found")
}

func TestChargeSavedCard(t *testing.T) {
	c := setup(t)
	app := c.app("Subscriptions")
	secret, _ := c.newKey(app, "secret", "Server")
	id := c.savedCard("4111111111111111")
	key := testdb.Key()
	body := charge(2500)
	paid := c.with(secret, "POST", "/cards/"+id+"/charge", body, "Idempotency-Key", key)
	c.want(paid, 201, "")
	if paid.Body["state"] != "sandbox_confirmed" || paid.Body["card_id"] != id || paid.Body["application_id"] != app || paid.Body["amount_minor"] != float64(2500) {
		t.Fatal(paid.Body)
	}
	again := c.with(secret, "POST", "/cards/"+id+"/charge", body, "Idempotency-Key", key)
	c.want(again, 200, "")
	if again.Body["id"] != paid.Body["id"] || again.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal(again.Body)
	}
	c.want(c.with(secret, "POST", "/cards/"+id+"/charge", charge(3000), "Idempotency-Key", key), 409, "conflict")
	typ, data := c.hook(paid.Body["id"].(string), "intent.sandbox_confirmed")
	if typ != "payment.succeeded" || data["card_id"] != id {
		t.Fatal(typ, data)
	}
	c.want(c.with(secret, "POST", "/cards/"+id+"/charge", charge(2500), "Idempotency-Key", ""), 400, "invalid_idempotency_key")
	c.want(c.with(secret, "POST", "/cards/"+id+"/charge", charge(0), "Idempotency-Key", testdb.Key()), 422, "invalid_charge")
	c.want(c.with(secret, "POST", "/cards/"+id+"/charge", `{"amount_minor":100,"application_id":"`+c.app("Other")+`"}`, "Idempotency-Key", testdb.Key()), 403, "forbidden")
	c.want(c.with(secret, "POST", "/cards/00000000-0000-4000-8000-000000000000/charge", charge(100), "Idempotency-Key", testdb.Key()), 404, "not_found")

	// The card that pays at checkout declines every later charge.
	later := c.savedCard("4000000000000341")
	failed := c.do("maker", "POST", "/cards/"+later+"/charge", charge(2500))
	c.want(failed, 201, "")
	if failed.Body["state"] != "sandbox_failed" {
		t.Fatal(failed.Body)
	}
	if typ, data := c.hook(failed.Body["id"].(string), "intent.sandbox_failed"); typ != "payment.failed" || data["card_id"] != later {
		t.Fatal(typ, data)
	}

	// A removed card is never charged again.
	removed := c.do("maker", "POST", "/cards/"+id+"/remove", "{}")
	c.want(removed, 200, "")
	if removed.Body["state"] != "removed" || removed.Body["removed_at"] == nil {
		t.Fatal(removed.Body)
	}
	c.want(c.do("maker", "POST", "/cards/"+id+"/remove", "{}"), 200, "")
	c.want(c.with(secret, "POST", "/cards/"+id+"/charge", charge(100), "Idempotency-Key", testdb.Key()), 409, "card_removed")
	if list := c.do("auditor", "GET", "/cards?state=removed", ""); list.Body["total"] != float64(1) {
		t.Fatal(list.Body)
	}
	c.want(c.do("auditor", "GET", "/cards?state=gone", ""), 400, "invalid_filter")
	c.want(c.do("auditor", "GET", "/cards?limit=0", ""), 400, "invalid_pagination")

	// Another shop sees nothing of it.
	other := setup(t)
	other.want(other.do("owner", "GET", "/cards/"+later, ""), 404, "not_found")
	other.want(other.do("owner", "POST", "/cards/"+later+"/charge", charge(100)), 404, "not_found")
}

func TestSavedCardWebhooks(t *testing.T) {
	c := setup(t)
	customer := c.customer()
	token, made := c.session(saving(customer))
	c.state(c.pay(token, "card", saveCard("4111111111111111")), "paid")
	typ, data := c.hook(made["id"].(string), "checkout.paid")
	if typ != "checkout.completed" || data["customer_id"] != customer || data["saved_card_id"] == nil || data["saved_card_id"] == "" {
		t.Fatal(typ, data)
	}
}
