package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
)

// oneHuman is a person who signs in to two apps. Each app has its own number and its own ID for them.
type oneHuman struct {
	a, b    connected
	shop    client // the shop of the second app
	inA     string
	inB     string
	account string
}

func meet(t *testing.T) (*site, oneHuman) {
	t.Helper()
	s := newSite(t, "local")
	x := oneHuman{a: s.connect("signals", "people", "sign_in"), b: s.connect("signals", "people", "sign_in")}
	x.account = s.user()
	x.a.signsIn("", s, "subject_ref", "a-1")
	x.b.signsIn("", s, "subject_ref", "b-7")
	x.inA, x.inB = x.a.knows("a-1"), x.b.knows("b-7")
	x.shop = client{t, setup(t).h, x.b.shop}
	testdb.Fund(t, x.b.admin, x.b.shop.ID, 1_000_000)
	return s, x
}
func (a connected) knows(subject string) string {
	a.t.Helper()
	r := a.as(a.pass(""), "GET", "/people?subject_ref="+subject, "")
	a.want(r, 200, "")
	return r.Body["id"].(string)
}
func warning(person, kind, strength string, more map[string]any) string {
	v := map[string]any{"signal_id": newID(), "person_id": person, "kind": kind, "strength": strength, "seen_at": time.Now().UTC().Format(time.RFC3339)}
	for k, x := range more {
		v[k] = x
	}
	b, _ := json.Marshal(v)
	return string(b)
}
func (a connected) signed(path, body string) response {
	a.t.Helper()
	return a.as(a.pass(""), "POST", path, body, "CosmicForge-Signature", webhook.SignApp([]byte(body), time.Now(), a.key))
}
func (a connected) warns(person, kind, strength string) string {
	a.t.Helper()
	r := a.signed("/signals", warning(person, kind, strength, nil))
	a.want(r, 201, "")
	return r.Body["id"].(string)
}

// payee is a recipient that the shop knows by the app's own number, or by none.
func (c client) payee(reference string) string {
	c.t.Helper()
	body := recipientBody()
	if reference != "" {
		body = strings.TrimSuffix(body, "}") + `,"reference":"` + reference + `"}`
	}
	r := c.do("maker", "POST", "/recipients", body)
	c.want(r, 201, "")
	return r.Body["id"].(string)
}
func (c client) approvedPayout(recipient string) string {
	c.t.Helper()
	made := c.do("maker", "POST", "/payouts", payoutBody(recipient, 2500))
	c.want(made, 201, "")
	id := made.Body["id"].(string)
	c.want(c.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 200, "")
	return id
}
func (w worker) checks(shop, id string) []any {
	w.t.Helper()
	r := w.ask("cases/" + shop + "/" + id)
	w.want(r, 200, "")
	return r.Body["checks"].([]any)
}

// The point of it all: one app warns, and money for the same person waits in another one. Nobody there learns why.
func TestAWarningHoldsMoneyInAnotherApp(t *testing.T) {
	s, x := meet(t)
	to := x.shop.payee("b-7")
	x.shop.look(x.shop.approvedPayout(to), false)
	signal := x.a.warns(x.inA, "account_takeover", "suspected")
	id := x.shop.approvedPayout(to)
	x.shop.look(id, true)
	x.shop.look(x.shop.approvedPayout(x.shop.payee("")), false)
	x.shop.look(x.shop.approvedPayout(x.shop.payee("a-1")), false) // the number of another app means nothing here

	shown := x.shop.do("owner", "GET", "/intents/"+id, "")
	x.shop.want(shown, 200, "")
	if b, _ := json.Marshal(shown.Body); shown.Body["hold"] != "in_review" || strings.Contains(strings.ToLower(string(b)), "fraud") || strings.Contains(string(b), x.a.code) {
		t.Fatal(shown.Body)
	}
	for app, total := range map[*connected]float64{&x.a: 1, &x.b: 0} {
		r := app.as(app.pass(""), "GET", "/signals", "")
		app.want(r, 200, "")
		if r.Body["total"] != total {
			t.Fatal(app.code, r.Body)
		}
	}

	one, support := s.staffMember("compliance"), s.staffMember("support")
	if got := one.waiting(id); got == nil || got["why"] != "Fraud signal" {
		t.Fatal(got)
	}
	check := one.checks(x.shop.ID, id)[0].(map[string]any)
	found := check["signals"].([]any)[0].(map[string]any)
	if check["said"] != "in_review" || found["id"] != signal || found["app"] != x.a.code || found["part"] != "recipient" || found["state"] != "active" || check["inputs"].(map[string]any)["amount_minor"] != 2500.0 {
		t.Fatal(check)
	}
	if less := support.checks(x.shop.ID, id)[0].(map[string]any); less["signals"] != nil || strings.Contains(fmt.Sprint(less), signal) {
		t.Fatal(less)
	}

	// Taken back: new money moves again. What was held still needs a person.
	end := `{"id":"` + signal + `","reason":"mistake"}`
	x.b.want(x.b.signed("/signals/"+signal+"/withdraw", end), 404, "not_found")
	x.a.want(x.a.signed("/signals/"+newID()+"/withdraw", end), 422, "invalid_signal")
	x.a.want(x.a.signed("/signals/"+signal+"/withdraw", `{"id":"`+signal+`","reason":"Ada called"}`), 422, "invalid_signal")
	x.a.want(x.a.as(x.a.pass(""), "POST", "/signals/"+signal+"/withdraw", end), 401, "invalid_signature")
	for range 2 {
		r := x.a.signed("/signals/"+signal+"/withdraw", end)
		x.a.want(r, 200, "")
		if r.Body["state"] != "withdrawn" {
			t.Fatal(r.Body)
		}
	}
	x.shop.look(x.shop.approvedPayout(to), false)
	x.shop.look(id, true)
	if one.checks(x.shop.ID, id)[0].(map[string]any)["signals"].([]any)[0].(map[string]any)["state"] != "withdrawn" {
		t.Fatal("the case shows what became of the signal")
	}
}

// Every payout account of the person waits, whatever it is called. Somebody else's account that is called like the person does not.
func TestAWarningFindsEveryPayoutAccount(t *testing.T) {
	_, x := meet(t)
	account := func(reference, subject string) string {
		t.Helper()
		r := x.shop.do("maker", "POST", "/recipients", strings.TrimSuffix(recipientBody(), "}")+`,"reference":"`+reference+`","subject_ref":"`+subject+`"}`)
		x.shop.want(r, 201, "")
		return r.Body["id"].(string)
	}
	one, two, other := account("acc-1", "b-7"), account("acc-2", "b-7"), account("b-7", "b-8")
	x.shop.look(x.shop.approvedPayout(one), false)
	x.a.warns(x.inA, "mule", "suspected")
	x.shop.look(x.shop.approvedPayout(one), true)
	x.shop.look(x.shop.approvedPayout(two), true)
	x.shop.look(x.shop.approvedPayout(other), false)
}

// A mere suspicion of the less certain kinds counts only when two apps have it, or when one is sure.
func TestTwoAppsTogetherAreStronger(t *testing.T) {
	_, x := meet(t)
	to := x.shop.payee("b-7")
	x.a.warns(x.inA, "payment_abuse", "suspected")
	x.a.warns(x.inA, "fraud_ring", "suspected")
	x.shop.look(x.shop.approvedPayout(to), false)
	x.b.warns(x.inB, "payment_abuse", "suspected")
	x.shop.look(x.shop.approvedPayout(to), true)

	_, y := meet(t)
	y.a.warns(y.inA, "payment_abuse", "confirmed")
	y.shop.look(y.shop.approvedPayout(y.shop.payee("b-7")), true)

	// A signal ends by itself.
	_, z := meet(t)
	z.a.exec(`insert into cufs.signals(app_id,signal_id,app_person_id,kind,strength,seen_at,reported_at,ends_at,body,body_hash,signature)
 select l.app_id,gen_random_uuid(),l.id,'mule','confirmed',now()-interval '91 days',now()-interval '91 days',now()-interval '1 second','{}',repeat('0',64),'x' from cufs.app_people l where l.id=$1`, z.inA)
	z.shop.look(z.shop.approvedPayout(z.shop.payee("b-7")), false)
}

// Whoever took over an account asks for money or approves it, or gets a refund. That counts as well.
func TestAWarningAboutWhoAsksApprovesOrIsRefunded(t *testing.T) {
	s, x := meet(t)
	s.joins(x.b.shop.ID, x.account, "maker")
	x.a.warns(x.inA, "account_takeover", "suspected")
	base, other := "/v1/merchants/"+x.b.shop.ID, x.shop.payee("")
	s.stepUp()
	made := s.send("POST", base+"/payouts", payoutBody(other, 2500), "Idempotency-Key", testdb.Key())
	s.want(made, 201, "")
	id := made.Body["id"].(string)
	x.shop.want(x.shop.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 200, "")
	x.shop.look(id, true)
	staff := s.staffMember("auditor")
	part := func(id string) any {
		return staff.checks(x.shop.ID, id)[0].(map[string]any)["signals"].([]any)[0].(map[string]any)["part"]
	}
	if got := part(id); got != "requester" {
		t.Fatal(got)
	}
	s.joins(x.b.shop.ID, x.account, "checker")
	asked := x.shop.do("maker", "POST", "/payouts", payoutBody(other, 2500))
	x.shop.want(asked, 201, "")
	id = asked.Body["id"].(string)
	s.want(s.send("POST", base+"/intents/"+id+"/approve", `{"reason":"ok"}`, "Idempotency-Key", testdb.Key()), 200, "")
	x.shop.look(id, true)
	if got := part(id); got != "approver" {
		t.Fatal(got)
	}

	customer := x.shop.do("owner", "POST", "/customers", `{"value":"b-7"}`)
	x.shop.want(customer, 201, "")
	token, session := x.shop.session(fmt.Sprintf(`{"amount_minor":5000,"return_url":"https://shop.example/done","customer_id":"%s","customer":{"email":"ada@example.com"}}`, customer.Body["id"]))
	x.shop.state(x.shop.pay(token, "card", card("4111111111111111")), "paid")
	paid := session["payment_id"].(string)
	refund := x.shop.do("maker", "POST", "/intents", `{"kind":"refund","amount_minor":1000,"currency":"NGN","payment_id":"`+paid+`"}`)
	x.shop.want(refund, 201, "")
	id = refund.Body["id"].(string)
	x.shop.want(x.shop.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 200, "")
	x.shop.look(id, true)
	if got := part(id); got != "customer" {
		t.Fatal(got)
	}
}

func TestAWrongWarningIsDismissedByTwoPeople(t *testing.T) {
	s, x := meet(t)
	signal, to := x.a.warns(x.inA, "mule", "suspected"), x.shop.payee("b-7")
	x.b.warns(x.inB, "fake_activity", "suspected")
	one, two, auditor, support := s.staffMember("compliance"), s.staffMember("compliance"), s.staffMember("auditor"), s.staffMember("support")
	path := "signals/" + signal + "/"
	support.want(support.ask("signals"), 403, "forbidden")
	auditor.want(auditor.act(path+"dismiss", "reason", "x"), 403, "forbidden")
	one.want(one.act(path+"agree", "reason", "x"), 409, "conflict")
	one.want(one.act(path+"dismiss"), 422, "invalid_request")
	one.want(one.act(path+"delete", "reason", "x"), 422, "invalid_request")
	one.want(one.act("signals/"+newID()+"/dismiss", "reason", "x"), 404, "not_found")
	one.want(one.act(path+"dismiss", "reason", "Another person with the same card"), 200, "")
	one.want(one.act(path+"agree", "reason", "Myself"), 409, "somebody_else_must")
	x.shop.look(x.shop.approvedPayout(to), true)
	two.want(two.act(path+"keep", "reason", "Not sure"), 200, "")
	two.want(two.act(path+"dismiss", "reason", "Now I am"), 200, "")
	one.stale()
	one.want(one.act(path+"agree", "reason", "Yes"), 403, "second_step_required")
	one.exec("update cufs.sessions set verified_at=now() where token_hash=$1", testdb.Hash(one.cookie.Value))
	one.want(one.act(path+"agree", "reason", "Yes"), 200, "")
	two.want(two.act(path+"dismiss", "reason", "Again"), 409, "conflict")

	list := auditor.ask("signals?signal_state=dismissed&limit=100")
	auditor.want(list, 200, "")
	var got map[string]any
	for _, v := range list.Body["items"].([]any) {
		if m := v.(map[string]any); m["id"] == signal {
			got = m
		}
	}
	if got == nil || got["dismissed_by"] != one.name || got["dismiss_asked_by"] != two.name || got["app"] != x.a.code {
		t.Fatal(got)
	}
	// Staff see that two apps speak of the same person.
	if r := auditor.ask("signals?person=" + got["person_id"].(string)); r.Body["total"] != 2.0 {
		t.Fatal(r.Body)
	}
	if r := x.a.as(x.a.pass(""), "GET", "/signals?person="+x.inA, ""); r.Body["items"].([]any)[0].(map[string]any)["state"] != "dismissed" {
		t.Fatal(r.Body)
	}
	x.shop.look(x.shop.approvedPayout(to), false)
	log := auditor.ask("log?about=" + signal)
	if log.Body["total"] != 4.0 {
		t.Fatal(log.Body)
	}
}

func TestWhatAnAppMayWarnAbout(t *testing.T) {
	s := newSite(t, "local")
	a, b := s.connect("signals", "people"), s.connect("events", "people", "read")
	person := a.as(a.pass(""), "POST", "/people", `{"subject_ref":"p-1","roles":["driver"]}`).Body["id"].(string)
	theirs := b.as(b.pass(""), "POST", "/people", `{"subject_ref":"p-1","roles":["driver"]}`).Body["id"].(string)
	good := warning(person, "mule", "suspected", map[string]any{"reference": "CASE-1"})
	first := a.signed("/signals", good)
	a.want(first, 201, "")
	again := a.signed("/signals", good)
	a.want(again, 200, "")
	if again.Body["id"] != first.Body["id"] || again.Header.Get("Idempotent-Replay") != "true" || first.Body["state"] != "active" || first.Body["reference"] != "CASE-1" {
		t.Fatal(first.Body, again.Body)
	}
	a.want(a.signed("/signals", strings.Replace(good, "suspected", "confirmed", 1)), 409, "conflict")
	for _, bad := range []struct {
		body string
		code int
		why  string
	}{
		{warning(person, "mule", "suspected", map[string]any{"notes": "Ada has the flu"}), 400, "invalid_json"},
		{warning(person, "mule", "suspected", map[string]any{"reference": "Ada has the flu"}), 422, "invalid_signal"},
		{warning(person, "mule", "perhaps", nil), 422, "invalid_signal"},
		{warning(person, "ill", "suspected", nil), 422, "invalid_signal"},
		{warning(person, "mule", "suspected", map[string]any{"seen_at": time.Now().Add(time.Hour)}), 422, "invalid_signal"},
		{warning(theirs, "mule", "suspected", nil), 404, "person_not_found"},
		{warning(newID(), "mule", "suspected", nil), 404, "person_not_found"},
	} {
		if r := a.signed("/signals", bad.body); r.Code != bad.code || r.Body["code"] != bad.why {
			t.Errorf("%s: %d %v", bad.body, r.Code, r.Body)
		}
	}
	fresh := warning(person, "mule", "suspected", nil)
	a.want(a.as(a.pass(""), "POST", "/signals", fresh), 401, "invalid_signature")
	a.want(a.as(a.pass(""), "POST", "/signals", fresh, "CosmicForge-Signature", webhook.SignApp([]byte(fresh), time.Now(), b.key)), 401, "invalid_signature")
	b.want(b.signed("/signals", warning(theirs, "mule", "suspected", nil)), 403, "forbidden")
	b.want(b.as(b.pass(""), "GET", "/signals", ""), 403, "forbidden")
	a.want(a.signed("/app-events", a.event("order.delivered", "O-1", 1, nil)), 403, "forbidden")
	if r := a.as(a.pass(""), "GET", "/signal-kinds", ""); r.Code != 200 || len(r.Body["items"].([]any)) != 6 {
		t.Fatal(r)
	}
	// No person of a shop and no secret key gets near it.
	c, text := setup(t), func(s string) func() string { return func() string { return s } }
	c.everyRole([]access{{"GET", text("/signals"), text(""), 0, nil}, {"GET", text("/signal-kinds"), text(""), 0, nil}, {"POST", text("/signals"), text("{}"), 0, nil},
		{"POST", text("/signals/11111111-1111-4111-8111-111111111111/withdraw"), text("{}"), 0, nil}})
	secret, _ := c.newKey(c.app("Server"), "secret", "Server")
	c.want(c.with(secret, "GET", "/signals", ""), 403, "forbidden")

	// A broken or stolen app cannot hold up everybody.
	a.exec(`insert into cufs.signals(app_id,signal_id,app_person_id,kind,strength,seen_at,ends_at,body,body_hash,signature)
 select l.app_id,gen_random_uuid(),l.id,'mule','suspected',now(),now()+interval '1 day','{}',repeat('0',64),'x' from cufs.app_people l,generate_series(1,199) where l.id=$1`, person)
	a.want(a.signed("/signals", fresh), 429, "too_many_signals")
	a.want(a.signed("/signals", good), 200, "")

	// Even the API's own role cannot read around the functions, and not even the owner of the tables rewrites a signal.
	for _, q := range []string{"select 1 from cufs.signals", "select 1 from cufs.risk_basis", "select 1 from cufs.signal_rules", "select * from cufs.signals_about(gen_random_uuid(),gen_random_uuid())"} {
		if _, e := testdb.API(t).Exec(context.Background(), q); testdb.Code(e) != "42501" {
			t.Error(q, e)
		}
	}
	for _, q := range []string{"update cufs.signals set strength='confirmed' where app_person_id=$1", "delete from cufs.signals where app_person_id=$1", "update cufs.signals set dismissed_at=now() where app_person_id=$1"} {
		if _, e := s.admin.Exec(context.Background(), q, person); e == nil {
			t.Error(q)
		}
	}
}

// CosmicForge decides when a kind counts. Every answer of a check keeps the rule and the numbers behind it.
func TestSignalRulesAndWhatACheckKnew(t *testing.T) {
	s, x := meet(t)
	m, to := store.Merchants{Pool: s.admin}, x.shop.payee("b-7")
	set := func(acts string) {
		t.Helper()
		if e := m.SetSignalRule(context.Background(), financial.SignalRule{Kind: "fake_activity", ActsOn: acts, Days: 30}, "Test"); e != nil {
			t.Fatal(e)
		}
	}
	t.Cleanup(func() { set("strong") })
	set("off")
	x.a.warns(x.inA, "fake_activity", "confirmed")
	x.shop.look(x.shop.approvedPayout(to), false)
	set("any")
	x.shop.look(x.shop.approvedPayout(to), true)
	if e := m.SetSignalRule(context.Background(), financial.SignalRule{Kind: "nothing", ActsOn: "any", Days: 30}, "Test"); e == nil {
		t.Fatal("an unknown kind")
	}
	rules, e := m.SignalRules(context.Background())
	if e != nil || len(rules) != 6 {
		t.Fatal(rules, e)
	}

	c := setup(t)
	id := c.heldPayout()
	c.look(id, true)
	checks := s.staffMember("treasury_checker").checks(c.ID, id)
	first := checks[0].(map[string]any)
	if len(checks) != 1 || first["said"] != "in_review" || first["rule"].(map[string]any)["review_over_minor"] != 1000.0 || first["inputs"].(map[string]any)["amount_minor"] != 5000.0 || first["signals"] != nil {
		t.Fatal(checks)
	}
	if _, e := c.scoped("update cufs.risk_basis set said='allowed' where intent_id=$1", id); e == nil {
		t.Fatal("what a check knew never changes")
	}
}
