package api_test

import "testing"

func TestThePageHearsThatNobodyKnowsYet(t *testing.T) {
	c := setup(t)
	token, _ := c.session(withEmail())
	r := c.pay(token, "card", card("4000000000000259"))
	if r.Code != 202 || r.Body["payment_pending"] != true || r.Body["state"] != "open" {
		t.Fatal(r)
	}
	for step, body := range map[string]string{"card": card("4111111111111111"), "transfer": "{}", "cancel": "{}", "back": "{}"} {
		c.want(c.pay(token, step, body), 409, "payment_pending")
	}
	if r = c.pay(token, "", ""); r.Code != 200 || r.Body["payment_pending"] != true {
		t.Fatal(r)
	}
}

func TestStaffSeeTheProviders(t *testing.T) {
	s := newSite(t, "staging")
	treasury, support := s.staffMember("treasury_maker"), s.staffMember("support")
	support.want(support.ask("providers"), 403, "forbidden")
	r := treasury.ask("providers")
	treasury.want(r, 200, "")
	first := r.Body["items"].([]any)[0].(map[string]any)
	able := first["capabilities"].([]any)[0].(map[string]any)
	if first["code"] != "simulator" || first["state"] != "active" || able["health"] != "ok" || able["currency"] != "NGN" {
		t.Fatal(first)
	}
}
