package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

const why = `{"reason":"The customer asked by email"}`

// admin runs SQL of the tables' owner in the shop.
func (c client) admin(sql string, args ...any) {
	c.t.Helper()
	if e := store.Scoped(context.Background(), testdb.Migrator(c.t), c.ID, func(tx pgx.Tx) error {
		_, e := tx.Exec(context.Background(), sql, args...)
		return e
	}); e != nil {
		c.t.Fatal(e)
	}
}

// receipted is what the worker does once the receipts have left.
func (c client) receipted() {
	c.t.Helper()
	c.admin("update cufs.checkout_sessions set receipt_state='sent' where tenant_id=$1 and receipt_state='queued'", c.ID)
}
func text(v any) string { b, _ := json.Marshal(v); return string(b) }

// bought is a customer who paid with a card, kept it, and gave every detail that a checkout can hold.
func (c client) bought() (customer, session, payment string) {
	c.t.Helper()
	customer = c.customer()
	token, made := c.session(fmt.Sprintf(`{"amount_minor":5000,"return_url":"https://shop.example/done?who=ada","description":"Dress for Ada","items":[{"name":"Dress size 12","quantity":1,"amount_minor":5000}],
 "metadata":{"room":"Ada's room"},"customer_id":"%s","save_card":true,"customer":{"email":"ada@example.com","phone":"+2348012345678"}}`, customer))
	paid := c.pay(token, "card", saveCard("4111111111111111"))
	c.state(paid, "paid")
	return customer, made["id"].(string), made["payment_id"].(string)
}

func TestConsentsAreGivenAndWithdrawn(t *testing.T) {
	c := setup(t)
	id := c.customer()
	path, soon := "/customers/"+id+"/consents", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	good := `{"purpose":"contact","notice":"news-2","ends_at":"` + soon + `"}`
	if r := c.do("auditor", "GET", "/consent-purposes", ""); r.Code != 200 || len(r.Body["items"].([]any)) != 4 {
		t.Fatal(r)
	}
	for _, bad := range []string{`{"purpose":"saved_card","notice":"x","ends_at":"` + soon + `"}`, `{"purpose":"nothing","notice":"x","ends_at":"` + soon + `"}`, `{"purpose":"contact","notice":"two words","ends_at":"` + soon + `"}`,
		`{"purpose":"contact","notice":"x"}`, `{"purpose":"contact","notice":"x","ends_at":"2020-01-01T00:00:00Z"}`, `{"purpose":"contact","notice":"x","ends_at":"2099-01-01T00:00:00Z"}`} {
		c.want(c.do("maker", "POST", path, bad), 422, "invalid_request")
	}
	c.want(c.do("auditor", "POST", path, good), 403, "forbidden")
	c.want(c.do("maker", "POST", "/customers/"+setup(t).customer()+"/consents", good), 404, "not_found")
	first, second := c.do("maker", "POST", path, good), c.do("developer", "POST", path, good)
	c.want(first, 201, "")
	c.want(second, 201, "")
	other := c.do("maker", "POST", path, strings.Replace(good, "contact", "share_data", 1))
	c.want(other, 201, "")
	withdrawn := c.do("maker", "POST", "/consents/"+first.Body["id"].(string)+"/withdraw", "{}")
	if c.want(withdrawn, 200, ""); withdrawn.Body["state"] != "withdrawn" || withdrawn.Body["withdrawn_at"] == nil {
		t.Fatal(withdrawn.Body)
	}
	states := map[string]int{}
	for _, x := range c.do("auditor", "GET", path, "").Body["items"].([]any) {
		m := x.(map[string]any)
		states[m["purpose"].(string)+" "+m["state"].(string)]++
	}
	if fmt.Sprint(states) != "map[contact withdrawn:2 share_data active:1]" { // no older yes for the same thing is left
		t.Fatal(states)
	}
	again := c.do("maker", "POST", "/consents/"+first.Body["id"].(string)+"/withdraw", "{}")
	if c.want(again, 200, ""); again.Body["withdrawn_at"] != withdrawn.Body["withdrawn_at"] {
		t.Fatal(again.Body)
	}
}

func TestACardLivesAsLongAsItsConsent(t *testing.T) {
	c := setup(t)
	card := c.savedCard("4111111111111111")
	customer := c.do("auditor", "GET", "/cards/"+card, "").Body["customer_id"].(string)
	items := func() map[string]any {
		return c.do("auditor", "GET", "/customers/"+customer+"/consents", "").Body["items"].([]any)[0].(map[string]any)
	}
	x := items()
	if x["purpose"] != "saved_card" || x["card_id"] != card || x["source"] != "checkout" || x["state"] != "active" || x["ends_at"].(string)[:10] != "2030-12-31" { // midnight in Lagos
		t.Fatal(x)
	}
	c.want(c.do("maker", "POST", "/cards/"+card+"/charge", charge(100)), 201, "")
	c.want(c.do("developer", "POST", "/consents/"+x["id"].(string)+"/withdraw", "{}"), 403, "forbidden") // who cannot remove a card
	c.want(c.do("maker", "POST", "/consents/"+x["id"].(string)+"/withdraw", "{}"), 200, "")
	c.want(c.do("maker", "POST", "/cards/"+card+"/charge", charge(100)), 409, "card_removed")
	// The other way round: the shop removes the card, and the consent ends with it.
	card = c.savedCard("4111111111111111")
	customer = c.do("auditor", "GET", "/cards/"+card, "").Body["customer_id"].(string)
	c.want(c.do("maker", "POST", "/cards/"+card+"/remove", "{}"), 200, "")
	if x = items(); x["state"] != "withdrawn" {
		t.Fatal(x)
	}
}

func TestACustomersDetailsAreGivenCorrectedAndErased(t *testing.T) {
	c := setup(t)
	hook := c.endpoint()
	customer, session, payment := c.bought()
	refund := c.do("maker", "POST", "/intents", refundBody(payment, "1000"))
	c.want(refund, 201, "")
	c.admin(`insert into cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_type,resource_id,payload) select $1::uuid,'sandbox',$2::uuid,'x.y',r,
  '{"id":"evt_1","type":"x.y","data":{"object":"o","customer_email":"ada@example.com","metadata":{"room":"Ada''s room"},"amount_minor":5}}' from unnest($3::uuid[]) r`, c.ID, hook, []string{session, payment, refund.Body["id"].(string)})

	for _, step := range []string{"/export", "/erase"} {
		for _, role := range []string{"maker", "checker", "developer", "auditor"} {
			c.want(c.do(role, "POST", "/customers/"+customer+step, why), 403, "forbidden")
		}
		c.want(c.do("owner", "POST", "/customers/"+customer+step, `{"reason":""}`), 422, "invalid_reason")
		c.want(setup(t).do("owner", "POST", "/customers/"+customer+step, why), 404, "not_found")
	}
	given := c.do("owner", "POST", "/customers/"+customer+"/export", why)
	c.want(given, 200, "")
	for _, part := range []string{"ada@example.com", "+2348012345678", "Dress size 12", "Ada's room", "Dress for Ada", "1111", payment, refund.Body["id"].(string), "saved_card"} {
		if !strings.Contains(text(given.Body), strings.ReplaceAll(part, "'", `'`)) {
			t.Fatal("missing:", part, text(given.Body))
		}
	}
	if s := text(given.Body); strings.Contains(s, "4111111111111111") || strings.Contains(s, `"later"`) {
		t.Fatal(s)
	}

	fix := "/customers/" + customer + "/correct"
	for _, bad := range []string{`{"reason":"x"}`, `{"email":"nobody","reason":"x"}`, `{"email":"a@example.com"}`, `{"reference":" x","reason":"x"}`, `{"reference":"","reason":"x"}`} {
		c.want(c.do("owner", "POST", fix, bad), 422, "invalid_request")
	}
	c.want(c.do("owner", "POST", "/customers", `{"value":"taken"}`), 201, "")
	c.want(c.do("owner", "POST", fix, `{"reference":"taken","reason":"x"}`), 409, "conflict")
	fixed := c.do("owner", "POST", fix, `{"email":"ada.obi@example.com","reason":"Wrong address"}`)
	if c.want(fixed, 200, ""); text(fixed.Body["details"]) != `{"corrected":["email"]}` {
		t.Fatal(fixed.Body)
	}
	found := c.do("auditor", "GET", "/customers?q=ada.obi", "").Body["items"].([]any)
	if len(found) != 1 || found[0].(map[string]any)["email"] != "ada.obi@example.com" {
		t.Fatal(found)
	}

	// Not while the receipt, the refund or a dispute still needs them.
	erase := "/customers/" + customer + "/erase"
	c.want(c.do("owner", "POST", erase, why), 409, "still_in_use")
	c.receipted()
	c.want(c.do("owner", "POST", erase, why), 409, "still_in_use")
	c.want(c.do("checker", "POST", "/intents/"+refund.Body["id"].(string)+"/reject", `{"reason":"no"}`), 200, "")
	done := c.do("owner", "POST", erase, why)
	c.want(done, 200, "")
	if text(done.Body["details"]) != `{"erased":{"cards":1,"checkouts":1,"other_consents":0},"kept":{"disputes":0,"payments":1,"refunds":1}}` {
		t.Fatal(text(done.Body))
	}
	c.want(c.do("owner", "POST", erase, why), 404, "not_found")
	c.want(c.do("owner", "POST", fix, `{"email":"a@example.com","reason":"x"}`), 404, "not_found")

	left := c.do("owner", "POST", "/customers/"+customer+"/export", why)
	c.want(left, 200, "")
	seen := text(left.Body) + text(c.do("owner", "GET", "/checkout-sessions/"+session, "").Body) + text(c.do("owner", "GET", "/customers?q=erased", "").Body) + text(c.do("owner", "GET", "/webhook-deliveries", "").Body) +
		text(c.do("owner", "GET", "/intents/"+payment, "").Body) + text(c.do("owner", "GET", "/privacy-requests", "").Body)
	for _, part := range []string{"ada@", "ada.obi@", "80123", "Dress", "room", "who=ada", "buyer:"} {
		if strings.Contains(seen, part) {
			t.Fatal("still there:", part, seen)
		}
	}
	for _, part := range []string{"erased-" + customer, `"amount_minor":"5000"`, "https://shop.example/", "1111"} {
		if !strings.Contains(seen, part) {
			t.Fatal("gone:", part, seen)
		}
	}
	var bodies string
	if e := store.Scoped(t.Context(), testdb.Migrator(t), c.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), "select string_agg(payload::text,'') from cufs.webhook_deliveries").Scan(&bodies)
	}); e != nil || strings.Contains(bodies, "ada@") || strings.Contains(bodies, "room") || strings.Count(bodies, `"amount_minor": 5`) < 3 {
		t.Fatal(bodies, e)
	}

	// Nothing new for somebody who was erased.
	c.want(c.do("maker", "POST", "/checkout-sessions", saving(customer)), 404, "not_found")
	c.want(c.do("maker", "POST", "/customers/"+customer+"/consents", `{"purpose":"contact","notice":"x","ends_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`), 404, "not_found")

	log := c.do("auditor", "GET", "/privacy-requests?customer="+customer, "")
	c.want(log, 200, "")
	kinds := []string{}
	for _, x := range log.Body["items"].([]any) {
		m := x.(map[string]any)
		kinds = append(kinds, m["kind"].(string)+" "+m["outcome"].(string))
	}
	if fmt.Sprint(kinds) != "[export done erasure done erasure still_in_use erasure still_in_use correction done export done]" {
		t.Fatal(kinds)
	}
	c.want(c.do("maker", "GET", "/privacy-requests", ""), 403, "forbidden")
}

func TestAGuestsCheckoutIsErased(t *testing.T) {
	c := setup(t)
	token, made := c.session(withEmail())
	erase := "/checkout-sessions/" + made["id"].(string) + "/erase"
	c.want(c.do("owner", "POST", erase, why), 409, "still_in_use")
	c.state(c.pay(token, "card", card("4111111111111111")), "paid")
	c.receipted()
	c.want(c.do("maker", "POST", erase, why), 403, "forbidden")
	c.want(c.do("owner", "POST", erase, why), 200, "")
	c.want(c.do("owner", "POST", erase, why), 404, "not_found")
	page := c.pay(token, "", "") // the link still works, and says no more than that it was paid
	c.state(page, "paid")
	if s := text(page.Body); strings.Contains(s, "buyer@") || strings.Contains(s, "Shoes") || !strings.Contains(s, "https://shop.example/") {
		t.Fatal(s)
	}
}

func TestPrivacyNeedsASecondStep(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	shop, e := store.Merchants{Pool: s.admin}.Create(t.Context(), "Ada Market", email)
	if e != nil {
		t.Fatal(e)
	}
	base := "/v1/merchants/" + shop.ID
	s.want(s.signIn(email, goodPassword), 200, "")
	made := s.send("POST", base+"/customers", `{"value":"ada"}`)
	s.want(made, 201, "")
	customer := made.Body["id"].(string)
	s.stale()
	for _, step := range []string{"/export", "/erase"} {
		s.want(s.send("POST", base+"/customers/"+customer+step, why), 403, "second_step_required")
	}
	s.want(s.send("POST", base+"/customers/"+customer+"/correct", `{"email":"a@example.com","reason":"x"}`), 403, "second_step_required")
}

func TestALegalHoldKeepsDetails(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	customer, session, payment := c.bought()
	c.receipted()
	ada, obi, auditor, support := s.staffMember("compliance"), s.staffMember("compliance"), s.staffMember("auditor"), s.staffMember("support")
	erase := "/customers/" + customer + "/erase"
	set := func(pairs ...string) string {
		t.Helper()
		r := ada.act("holds", append([]string{"merchant_id", c.ID, "reason", "Court order 7"}, pairs...)...)
		ada.want(r, 201, "")
		return r.Body["id"].(string)
	}
	support.want(support.ask("holds"), 403, "forbidden")
	support.want(support.act("holds", "merchant_id", c.ID, "reason", "x"), 403, "forbidden")
	auditor.want(auditor.act("holds", "merchant_id", c.ID, "reason", "x"), 403, "forbidden")
	ada.want(ada.act("holds", "merchant_id", c.ID, "reason", ""), 422, "invalid_request")
	ada.want(ada.act("holds", "merchant_id", c.ID, "customer_id", customer, "payment_id", payment, "reason", "x"), 422, "invalid_request")
	ada.want(ada.act("holds", "merchant_id", setup(t).ID, "customer_id", customer, "reason", "x"), 404, "not_found")

	for _, about := range [][]string{{}, {"customer_id", customer}, {"payment_id", payment}} {
		id := set(about...)
		r := c.do("owner", "POST", erase, why)
		c.want(r, 409, "must_be_kept")
		c.want(c.do("owner", "POST", "/checkout-sessions/"+session+"/erase", why), 409, "must_be_kept")
		c.want(c.do("owner", "POST", "/customers/"+customer+"/correct", `{"email":"a@example.com","reason":"x"}`), 409, "must_be_kept")
		if seen := text(r.Body) + text(c.do("owner", "GET", "/privacy-requests", "").Body); strings.Contains(seen, "Court") || strings.Contains(seen, id) {
			t.Fatal("the shop learns why:", seen)
		}
		if list := text(auditor.ask("holds").Body); !strings.Contains(list, id) || !strings.Contains(list, "Court order 7") {
			t.Fatal(list)
		}
		ada.want(ada.act("holds/"+id+"/end", "reason", "Over"), 409, "somebody_else_must")
		obi.want(obi.act("holds/"+id+"/end", "reason", "Over"), 200, "")
		obi.want(obi.act("holds/"+id+"/end", "reason", "Over"), 409, "conflict")
		if strings.Contains(text(auditor.ask("holds").Body), id) || !strings.Contains(text(auditor.ask("holds?state=all").Body), id) {
			t.Fatal("open holds and all of them")
		}
	}
	// Somebody else's hold changes nothing here.
	ada.want(ada.act("holds", "merchant_id", c.ID, "customer_id", c.customer(), "reason", "Another case"), 201, "")
	c.want(c.do("owner", "POST", erase, why), 200, "")
	if log := text(auditor.ask("log?merchant=" + c.ID).Body); !strings.Contains(log, "hold.set") || !strings.Contains(log, "hold.ended") {
		t.Fatal(log)
	}
}
