package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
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
	if items := events.Body["items"].([]any); len(items) != 9 || events.Body["signature_header"] != "CosmicForge-Signature" {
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
