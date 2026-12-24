package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

const hook = `{"url":"https://hooks.example.com/cufs","description":"Orders server","events":["payment.succeeded","refund.succeeded"]}`

// endpoint makes an endpoint as the shop's developer and gives its ID.
func (c client) endpoint() string {
	c.t.Helper()
	r := c.do("developer", "POST", "/webhooks", hook)
	c.want(r, 201, "")
	return r.Body["endpoint"].(map[string]any)["id"].(string)
}

func TestWebhookSecretIsShownOnce(t *testing.T) {
	c := setup(t)
	made := c.do("developer", "POST", "/webhooks", hook)
	c.want(made, 201, "")
	secret, _ := made.Body["secret"].(string)
	ep := made.Body["endpoint"].(map[string]any)
	if !strings.HasPrefix(secret, "whsec_") || len(secret) != 58 || ep["url"] != "https://hooks.example.com/cufs" || ep["enabled"] != true ||
		fmt.Sprint(ep["events"]) != "[payment.succeeded refund.succeeded]" || ep["description"] != "Orders server" {
		t.Fatal(made.Body)
	}
	id := ep["id"].(string)
	list := c.do("auditor", "GET", "/webhooks", "")
	c.want(list, 200, "")
	one := c.do("auditor", "GET", "/webhooks/"+id, "")
	c.want(one, 200, "")
	if s := fmt.Sprint(list.Body, one.Body); strings.Contains(s, secret[6:]) || strings.Contains(s, "nonce") || list.Body["max_endpoints"] != float64(10) {
		t.Fatal("the secret or what makes it was shown again", s)
	}
	var stored int
	if e := testdb.Migrator(t).QueryRow(context.Background(), `select count(*) from cufs.webhook_endpoints e where e.id=$1 and strpos(e::text,$2)>0`, id, secret[6:]).Scan(&stored); e != nil || stored != 0 {
		t.Fatal("the secret is stored", e)
	}
	rotated := c.do("owner", "POST", "/webhooks/"+id+"/rotate-secret", "{}")
	c.want(rotated, 200, "")
	if s := rotated.Body["secret"].(string); s == secret || !strings.HasPrefix(s, "whsec_") || rotated.Body["endpoint"].(map[string]any)["rotating_until"] == nil {
		t.Fatal(rotated.Body)
	}
	changed := c.do("developer", "POST", "/webhooks/"+id, `{"events":["dispute.updated"],"enabled":false,"description":""}`)
	c.want(changed, 200, "")
	if changed.Body["enabled"] != false || fmt.Sprint(changed.Body["events"]) != "[dispute.updated]" || changed.Body["description"] != nil || changed.Body["url"] != "https://hooks.example.com/cufs" {
		t.Fatal(changed.Body)
	}
	c.want(c.do("developer", "POST", "/webhooks/"+id+"/test", "{}"), 409, "conflict") // off: nothing to test
	events := c.do("auditor", "GET", "/webhook-events", "")
	c.want(events, 200, "")
	if items := events.Body["items"].([]any); len(items) != 11 || events.Body["signature_header"] != "CosmicForge-Signature" {
		t.Fatal(events.Body)
	}
}

func TestWebhookAddressesMustBePublic(t *testing.T) {
	c := setup(t)
	for _, url := range []string{"http://hooks.example.com", "https://localhost/x", "https://127.0.0.1/x", "https://10.0.0.7/x", "https://169.254.169.254/latest",
		"https://[::1]/x", "https://user:pass@hooks.example.com/x", "https://db.internal/x", "https://intranet/x", "javascript:alert(1)"} {
		c.want(c.do("developer", "POST", "/webhooks", `{"url":"`+url+`","events":["payment.succeeded"]}`), 422, "webhook_url_not_allowed")
	}
	for _, in := range []string{`{"url":"https://hooks.example.com","events":[]}`, `{"url":"https://hooks.example.com","events":["payment.*"]}`,
		`{"url":"https://hooks.example.com","events":["webhook.test"]}`, `{"url":"https://hooks.example.com","events":["payment.failed","payment.failed"]}`,
		`{"url":"https://hooks.example.com"}`, `{"events":["payment.failed"]}`, `{"url":"https://hooks.example.com","events":["payment.failed"],"description":"a\u0007b"}`} {
		c.want(c.do("developer", "POST", "/webhooks", in), 422, "invalid_request")
	}
	id := c.endpoint()
	c.want(c.do("developer", "POST", "/webhooks/"+id, `{"url":"https://192.168.1.1/x"}`), 422, "webhook_url_not_allowed")
	for range store.MaxEndpoints - 1 {
		c.endpoint()
	}
	c.want(c.do("developer", "POST", "/webhooks", hook), 409, "too_many_endpoints")
	c.want(c.do("developer", "GET", "/webhooks/"+testdb.Key(), ""), 404, "not_found")
}

func TestWebhookChangesNeedARecentCode(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	shop, e := store.Merchants{Pool: s.admin}.Create(context.Background(), "Ada Stores", email)
	if e != nil {
		t.Fatal(e)
	}
	hooks := "/v1/merchants/" + shop.ID + "/webhooks"
	s.want(s.signIn(email, goodPassword), 200, "")
	s.stale()
	s.want(s.send("POST", hooks, hook), 403, "second_step_required")
	s.stepUp()
	made := s.send("POST", hooks, hook)
	s.want(made, 201, "")
	one := hooks + "/" + made.Body["endpoint"].(map[string]any)["id"].(string)
	s.stale()
	s.want(s.send("POST", one, `{"url":"https://other.example.com/x"}`), 403, "second_step_required")
	s.want(s.send("POST", one+"/rotate-secret", "{}"), 403, "second_step_required")
	s.want(s.send("POST", one, `{"enabled":false}`), 200, "") // turning off, or choosing events, sends nothing anywhere new
	s.want(s.send("GET", hooks, ""), 200, "")
}

// finished makes a delivery that was tried once and given up: a test event that got a 500.
func (c client) finished(endpoint string) string {
	c.t.Helper()
	r := c.do("developer", "POST", "/webhooks/"+endpoint+"/test", "{}")
	c.want(r, 202, "")
	id := r.Body["delivery_id"].(string)
	if _, e := c.scoped("select count(*) from cufs.webhook_attempted($1,$2,500,'answered 500',12,'failed',null)", c.ID, id); e != nil {
		c.t.Fatal(e)
	}
	return id
}
func (c client) deliveries(query string) []any {
	c.t.Helper()
	r := c.do("auditor", "GET", "/webhook-deliveries"+query, "")
	c.want(r, 200, "")
	items := r.Body["items"].([]any)
	if r.Body["total"] != float64(len(items)) {
		c.t.Fatal(r.Body)
	}
	return items
}

func TestDeliveryLogs(t *testing.T) {
	c := setup(t)
	hook := c.endpoint()
	sent := c.do("developer", "POST", "/webhooks/"+hook+"/test", "{}")
	c.want(sent, 202, "")
	waiting := sent.Body["delivery_id"].(string)
	c.want(c.do("developer", "POST", "/webhook-deliveries/"+waiting+"/retry", "{}"), 409, "delivery_in_progress")
	failed := c.finished(hook)

	all := c.deliveries("")
	first := all[0].(map[string]any)
	if len(all) != 2 || first["id"] != failed || first["state"] != "failed" || first["last_status"] != float64(500) ||
		first["endpoint_url"] != "https://hooks.example.com/cufs" || first["event_type"] != "webhook.test" || !strings.HasPrefix(first["event_id"].(string), "evt_test_") {
		t.Fatal(all)
	}
	for query, want := range map[string]int{"?delivery=failed": 1, "?delivery=delivered": 0, "?endpoint=" + hook: 2, "?q=" + strings.ToUpper(failed): 1,
		"?q=" + strings.ReplaceAll(failed, "-", ""): 1, "?q=TEST-" + failed[:8]: 1, "?q=" + strings.ReplaceAll(failed, "-", "")[:12]: 1, "?q=hooks.example.com": 0, "?q=evt_" + testdb.Key(): 0, "?limit=1&offset=1": 1} {
		r := c.do("auditor", "GET", "/webhook-deliveries"+query, "")
		if items, _ := r.Body["items"].([]any); len(items) != want {
			t.Errorf("%s: %d %v, want %d", query, r.Code, r.Body, want)
		}
	}
	for _, bad := range []string{"?delivery=lost", "?endpoint=x", "?from=yesterday", "?limit=500"} {
		if r := c.do("auditor", "GET", "/webhook-deliveries"+bad, ""); r.Code != 400 {
			t.Errorf("%s: %d", bad, r.Code)
		}
	}

	one := c.do("auditor", "GET", "/webhook-deliveries/"+failed, "")
	c.want(one, 200, "")
	tries := one.Body["tries"].([]any)
	if len(tries) != 1 || tries[0].(map[string]any)["status"] != float64(500) || one.Body["payload"].(map[string]any)["type"] != "webhook.test" {
		t.Fatal(one.Body)
	}

	// Sending again makes a new delivery with the same body, so the shop's server sees the same event ID.
	again := c.do("developer", "POST", "/webhook-deliveries/"+failed+"/retry", "{}")
	c.want(again, 202, "")
	if again.Body["retry_of"] != failed || again.Body["state"] != "pending" || again.Body["event_id"] != first["event_id"] || again.Body["id"] == failed {
		t.Fatal(again.Body)
	}
	c.want(c.do("developer", "POST", "/webhooks/"+hook, `{"enabled":false}`), 200, "")
	c.want(c.do("developer", "POST", "/webhook-deliveries/"+failed+"/retry", "{}"), 409, "endpoint_disabled")
	c.want(c.do("auditor", "GET", "/webhook-deliveries/"+testdb.Key(), ""), 404, "not_found")
}

func TestDeliveryLogsMaskTheCustomersEmail(t *testing.T) {
	c := setup(t)
	hook := c.endpoint()
	var id string
	e := store.Scoped(context.Background(), testdb.Migrator(t), c.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `insert into cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_type,payload)
  values($1,'sandbox',$2,'checkout.completed',$3) returning id::text`, c.ID, hook,
			`{"id":"evt_6ed833ef6a0244c98bda78cb0f476c2a","type":"checkout.completed","data":{"object":"checkout_session","customer_email":"adaobi@example.com"}}`).Scan(&id)
	})
	if e != nil {
		t.Fatal(e)
	}
	r := c.do("auditor", "GET", "/webhook-deliveries/"+id, "")
	c.want(r, 200, "")
	if got := fmt.Sprint(r.Body["payload"]); strings.Contains(got, "adaobi@") || !strings.Contains(got, "ad•••@example.com") {
		t.Fatal(got)
	}
	// The console shows the event as EVT-6ED833EF, and people search for what they see.
	if found := c.deliveries("?q=EVT-6ed833ef"); len(found) != 1 || found[0].(map[string]any)["event_id"] != "evt_6ed833ef6a0244c98bda78cb0f476c2a" {
		t.Fatal(found)
	}
}
