package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func (c client) app(name string) string {
	c.t.Helper()
	r := c.do("developer", "POST", "/applications", jsonBody("value", name))
	c.want(r, 201, "")
	return r.Body["id"].(string)
}
func (c client) newKey(app, kind, label string, ips ...string) (string, map[string]any) {
	c.t.Helper()
	list := `[]`
	if len(ips) > 0 {
		list = `["` + strings.Join(ips, `","`) + `"]`
	}
	r := c.do("developer", "POST", "/applications/"+app+"/keys", `{"kind":"`+kind+`","label":"`+label+`","allowed_ips":`+list+`}`)
	c.want(r, 201, "")
	return r.Body["value"].(string), r.Body["key"].(map[string]any)
}

func (c client) keyPath() string {
	c.t.Helper()
	app := c.app(testdb.Key())
	_, k := c.newKey(app, "secret", "Server")
	return "/applications/" + app + "/keys/" + k["id"].(string)
}

// with sends a request as a shop's server, using a key.
func (c client) with(key, method, path, body string, headers ...string) response {
	c.t.Helper()
	return c.do("", method, path, body, append([]string{"Authorization", "Bearer " + key}, headers...)...)
}

func TestSecretKeyIsShownOnceAndOpensOnlyItsShop(t *testing.T) {
	c := setup(t)
	app := c.app("Online store")
	secret, k := c.newKey(app, "secret", "Backend payments")
	if !strings.HasPrefix(secret, "sk_test_") || len(secret) != 60 || k["hint"] != "sk_test_…"+secret[56:] || k["value"] != nil {
		t.Fatal(secret, k)
	}
	list := c.do("developer", "GET", "/applications/"+app+"/keys", "")
	c.want(list, 200, "")
	if strings.Contains(fmt.Sprint(list.Body), secret[8:]) || list.Body["max_secret_keys"] != float64(5) {
		t.Fatal("a secret key was shown again")
	}
	var stored int
	if e := testdb.Migrator(t).QueryRow(context.Background(), `select count(*) from cufs.api_keys k where k.id=$1 and strpos(k::text,$2)>0`, k["id"], secret[8:]).Scan(&stored); e != nil || stored != 0 {
		t.Fatal("the secret key is stored", e)
	}
	for _, role := range []string{"maker", "checker", "auditor", "sandbox_operator"} {
		c.want(c.do(role, "GET", "/applications/"+app+"/keys", ""), 403, "forbidden")
	}

	c.want(c.with(secret, "GET", "/intents", ""), 200, "")
	paid := c.with(secret, "POST", "/intents", body("payment"))
	c.want(paid, 201, "")
	id := paid.Body["id"].(string)
	c.want(c.do("sandbox_operator", "POST", "/intents/"+id+"/simulate-confirm", ""), 200, "")
	refund := c.with(secret, "POST", "/intents", refundBody(id, "100"))
	c.want(refund, 201, "")
	if refund.Body["state"] != "approval_pending" {
		t.Fatal("a refund asked for by a key must wait for a person", refund.Body)
	}
	c.want(c.with(secret, "POST", "/intents", body("transfer")), 403, "forbidden")
	for _, call := range [][2]string{{"POST", "/intents/" + refund.Body["id"].(string) + "/approve"}, {"POST", "/intents/" + id + "/simulate-fail"},
		{"GET", "/team"}, {"GET", "/applications/" + app + "/keys"}, {"POST", "/applications/" + app + "/keys"}, {"POST", "/applications"}} {
		c.want(c.with(secret, call[0], call[1], `{"reason":"ok","value":"x"}`), 403, "forbidden")
	}
	other := setup(t)
	other.want(other.with(secret, "GET", "/intents", ""), 401, "unauthenticated")
	wrong := map[bool]string{true: "B", false: "A"}[secret[59] == 'A'] // a different last letter
	c.want(c.with(secret[:59]+wrong, "GET", "/intents", ""), 401, "unauthenticated")
	c.want(c.with("sk_test_short", "GET", "/intents", ""), 401, "unauthenticated")

	keys := c.do("developer", "GET", "/applications/"+app+"/keys", "").Body["items"].([]any)
	if used := keys[0].(map[string]any); used["last_used_at"] == nil || used["created_by"] == nil {
		t.Fatal("use is not recorded", used)
	}
}

func TestPublishableKeyIsPublicAndOpensNothing(t *testing.T) {
	c := setup(t)
	app := c.app("Checkout")
	public, k := c.newKey(app, "publishable", "Checkout page")
	if !strings.HasPrefix(public, "pk_test_") || k["value"] != public {
		t.Fatal(public, k)
	}
	c.want(c.with(public, "GET", "/intents", ""), 403, "publishable_key")
	c.want(c.do("developer", "POST", "/applications/"+app+"/keys", `{"kind":"publishable","label":"Second"}`), 409, "conflict")
	// Not a secret, so no second step and no limit beyond one at a time; rotating swaps it.
	r := c.do("developer", "POST", "/applications/"+app+"/keys/"+k["id"].(string)+"/rotate", "{}")
	c.want(r, 201, "")
	if r.Body["value"] == public || r.Body["key"].(map[string]any)["replaces"] != k["id"] {
		t.Fatal(r.Body)
	}
}

func TestRotateAndRevokeStopTheOldKeyAtOnce(t *testing.T) {
	c := setup(t)
	app := c.app("Online store")
	old, k := c.newKey(app, "secret", "Server")
	path := "/applications/" + app + "/keys/" + k["id"].(string)
	r := c.do("owner", "POST", path+"/rotate", "{}")
	c.want(r, 201, "")
	fresh := r.Body["value"].(string)
	c.want(c.with(old, "GET", "/intents", ""), 401, "unauthenticated")
	c.want(c.with(fresh, "GET", "/intents", ""), 200, "")
	c.want(c.do("owner", "POST", path+"/rotate", "{}"), 409, "conflict")
	c.want(c.do("owner", "POST", path+"/revoke", "{}"), 409, "conflict")

	next := "/applications/" + app + "/keys/" + r.Body["key"].(map[string]any)["id"].(string)
	c.want(c.do("developer", "POST", next+"/revoke", "{}"), 200, "")
	c.want(c.with(fresh, "GET", "/intents", ""), 401, "unauthenticated")
	c.want(c.do("developer", "POST", next+"/revoke", "{}"), 409, "conflict")
	ctx := context.Background()
	tx, e := testdb.Migrator(t).Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, e = tx.Exec(ctx, `select set_config('cufs.tenant_id',$1,true),set_config('cufs.mode','sandbox',true)`, c.ID)
	if e == nil {
		_, e = tx.Exec(ctx, `update cufs.api_keys set revoked_at=null,revoked_by=null where id=$1`, k["id"])
	}
	if e == nil || !strings.Contains(e.Error(), "revoked") {
		t.Fatal("a revoked key was brought back", e)
	}
}

func TestSecretKeysAreLimitedAndChecked(t *testing.T) {
	c := setup(t)
	app := c.app("Online store")
	for i := range 5 {
		c.newKey(app, "secret", "Server "+string(rune('A'+i)))
	}
	c.want(c.do("developer", "POST", "/applications/"+app+"/keys", `{"kind":"secret","label":"Sixth"}`), 409, "too_many_keys")
	other := c.app("Mobile app") // the limit is per application
	c.newKey(other, "secret", "Server")

	for _, in := range []string{`{"kind":"secret","label":""}`, `{"kind":"secret","label":"` + strings.Repeat("a", 61) + `"}`, `{"kind":"master","label":"x"}`,
		`{"kind":"secret","label":"a\nb"}`, `{"kind":"secret","label":"x","allowed_ips":["not an address"]}`, `{"kind":"secret","label":"x","allowed_ips":["10.0.0.1/8"]}`} {
		c.want(c.do("developer", "POST", "/applications/"+other+"/keys", in), 422, "invalid_request")
	}
	c.want(c.do("developer", "POST", "/applications/00000000-0000-4000-8000-000000000000/keys", `{"kind":"secret","label":"x"}`), 404, "not_found")
	c.want(c.do("developer", "GET", "/applications/not-an-id/keys", ""), 404, "not_found")
	elsewhere := setup(t)
	elsewhere.want(elsewhere.do("developer", "GET", "/applications/"+app+"/keys", ""), 404, "not_found")
}

func TestSecretKeyCanBeTiedToAddresses(t *testing.T) {
	c := setup(t)
	app := c.app("Online store")
	secret, k := c.newKey(app, "secret", "Server", "203.0.113.7", "2001:db8::/48")
	if ips := k["allowed_ips"].([]any); len(ips) != 2 || ips[0] != "203.0.113.7" {
		t.Fatal(k)
	}
	c.want(c.with(secret, "GET", "/intents", "", "X-Forwarded-For", "203.0.113.7"), 200, "")
	c.want(c.with(secret, "GET", "/intents", "", "X-Forwarded-For", "2001:db8:0:1::5"), 200, "")
	c.want(c.with(secret, "GET", "/intents", "", "X-Forwarded-For", "203.0.113.8"), 403, "address_not_allowed")
	// Only the last address counts: our gateway adds it, anything before it comes from the caller.
	c.want(c.with(secret, "GET", "/intents", "", "X-Forwarded-For", "203.0.113.7, 198.51.100.1"), 403, "address_not_allowed")
	c.want(c.with(secret, "GET", "/intents", ""), 403, "address_not_allowed")
}

func TestSecretKeysNeedARecentCode(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	email := s.person()
	shop, e := store.Merchants{Pool: s.admin}.Create(ctx, "Ada Stores", email)
	if e != nil {
		t.Fatal(e)
	}
	base := "/v1/merchants/" + shop.ID
	s.want(s.signIn(email, goodPassword), 200, "")
	made := s.send("POST", base+"/applications", jsonBody("value", "Online store"), "Idempotency-Key", testdb.Key())
	s.want(made, 201, "")
	keys := base + "/applications/" + made.Body["id"].(string) + "/keys"
	s.stale()
	s.want(s.send("POST", keys, `{"kind":"secret","label":"Server"}`, "Idempotency-Key", testdb.Key()), 403, "second_step_required")
	public := s.send("POST", keys, `{"kind":"publishable","label":"Checkout"}`, "Idempotency-Key", testdb.Key())
	s.want(public, 201, "") // a publishable key is not a secret
	s.want(s.send("GET", keys, ""), 200, "")
	s.stepUp()
	secret := s.send("POST", keys, `{"kind":"secret","label":"Server"}`, "Idempotency-Key", testdb.Key())
	s.want(secret, 201, "")
	id := secret.Body["key"].(map[string]any)["id"].(string)
	s.stale()
	s.want(s.send("POST", keys+"/"+id+"/rotate", "{}", "Idempotency-Key", testdb.Key()), 403, "second_step_required")
	s.want(s.send("POST", keys+"/"+id+"/revoke", "{}", "Idempotency-Key", testdb.Key()), 403, "second_step_required")
	s.stepUp()
	s.want(s.send("POST", keys+"/"+id+"/revoke", "{}", "Idempotency-Key", testdb.Key()), 200, "")
}
