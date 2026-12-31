package api_test

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/api"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
	"github.com/jackc/pgx/v5"
)

const back = "https://health.example.test/back?from=pay"

// connected is a CosmicForge app with its server's credentials.
type connected struct {
	*site
	shop              testdb.Tenant
	application, code string
	secret            string
	key               ed25519.PrivateKey
}

func (s *site) connect(scopes ...string) connected {
	s.t.Helper()
	a := connected{site: s.other(), shop: testdb.NewTenant(s.t, s.admin), code: "app-" + strings.ToLower(testdb.Key()[:12])}
	a.key = ed25519.NewKeyFromSeed([]byte(testdb.Key() + "123456"))
	if e := store.Scoped(context.Background(), s.admin, a.shop.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), "insert into cufs.applications(tenant_id,mode,name) values($1,'sandbox','Bookings') returning id::text", a.shop.ID).Scan(&a.application)
	}); e != nil {
		s.t.Fatal(e)
	}
	a.set(scopes...)
	a.renew()
	return a
}
func (a connected) set(scopes ...string) {
	a.t.Helper()
	e := store.Merchants{Pool: a.admin}.SetApp(context.Background(), store.ConnectedApp{Code: a.code, Name: "HealthNet", Merchant: a.shop.ID, Application: a.application, Scopes: scopes,
		Redirects: []string{back}, EventKey: base64.StdEncoding.EncodeToString(a.key.Public().(ed25519.PublicKey))})
	if e != nil {
		a.t.Fatal(e)
	}
}
func (a *connected) renew() {
	a.t.Helper()
	var e error
	if a.secret, e = (store.Merchants{Pool: a.admin}).AppSecret(context.Background(), a.code); e != nil {
		a.t.Fatal(e)
	}
}

// token asks for a pass as the app's server does. wrong is the OAuth error that is expected.
func (a connected) token(wrong string, form ...string) map[string]any {
	a.t.Helper()
	v := url.Values{"client_id": {a.code}, "client_secret": {a.secret}}
	for i := 0; i < len(form); i += 2 {
		v.Set(form[i], form[i+1])
	}
	r := a.send("POST", "/v1/oauth/token", v.Encode(), "Content-Type", "application/x-www-form-urlencoded", "Origin", "")
	got, _ := r.Body["error"].(string)
	if got != wrong || (r.Code == 200) != (wrong == "") {
		a.t.Fatalf("got %d %v, want %q", r.Code, r.Body, wrong)
	}
	return r.Body
}
func (a connected) pass(scope string) string {
	a.t.Helper()
	return a.token("", "grant_type", "client_credentials", "scope", scope)["access_token"].(string)
}
func (a connected) as(pass, method, path, body string, headers ...string) response {
	a.t.Helper()
	return a.send(method, "/v1/merchants/"+a.shop.ID+path, body, append([]string{"Authorization", "Bearer " + pass, "Origin", "", "Idempotency-Key", testdb.Key()}, headers...)...)
}

// ask is what an app puts in the address of our sign-in page.
func (a connected) ask(verifier string, more ...string) string {
	sum := sha256.Sum256([]byte(verifier))
	v := url.Values{"client_id": {a.code}, "redirect_uri": {back}, "response_type": {"code"}, "scope": {"openid email profile"}, "state": {"s 1"}, "nonce": {"n-1"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	for i := 0; i < len(more); i += 2 {
		v.Set(more[i], more[i+1])
	}
	return v.Encode()
}

// allow lets the person say yes, and gives the code that comes back to the app.
func (s *site) allow(request string) string {
	s.t.Helper()
	b, _ := json.Marshal(map[string]any{"request": request, "allow": true})
	r := s.send("POST", "/v1/oauth/authorise", string(b))
	s.want(r, 200, "")
	to, e := url.Parse(r.Body["redirect_to"].(string))
	if e != nil || to.Host != "health.example.test" || to.Query().Get("state") != "s 1" || to.Query().Get("from") != "pay" || to.Query().Get("iss") != "https://api.example.test" || len(to.Query().Get("code")) != 52 {
		s.t.Fatal(r.Body)
	}
	return to.Query().Get("code")
}
func (a connected) signsIn(wrong string, s *site, more ...string) map[string]any {
	a.t.Helper()
	verifier := testdb.Key() + testdb.Key()
	return a.token(wrong, append([]string{"grant_type", "authorization_code", "code", s.allow(a.ask(verifier)), "redirect_uri", back, "code_verifier", verifier}, more...)...)
}

// claims checks the statement with the public key that we publish, as an app does.
func (s *site) claims(token string) map[string]any {
	s.t.Helper()
	k := s.send("GET", "/v1/oauth/keys", "").Body["keys"].([]any)[0].(map[string]any)
	key, _ := base64.RawURLEncoding.DecodeString(k["x"].(string))
	p := strings.Split(token, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(p[2])
	head, _ := base64.RawURLEncoding.DecodeString(p[0])
	if !ed25519.Verify(key, []byte(p[0]+"."+p[1]), sig) || !strings.Contains(string(head), k["kid"].(string)) {
		s.t.Fatal("the statement is not signed with our key")
	}
	b, _ := base64.RawURLEncoding.DecodeString(p[1])
	out := map[string]any{}
	if e := json.Unmarshal(b, &out); e != nil {
		s.t.Fatal(e)
	}
	return out
}
func (s *site) user() string {
	s.t.Helper()
	email := s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	return email
}

// The point of it all: an app and a shop's server ask for the same payment in the same way, and the same rules answer.
func TestAnAppUsesTheSamePaymentsAsAShop(t *testing.T) {
	s := newSite(t, "local")
	a := s.connect("read", "payments")
	pass := a.pass("")
	c := client{t, a.h, a.shop}
	secret, _ := c.newKey(a.application, "secret", "Server")
	made := map[string]response{}
	for name, credential := range map[string]string{"app": pass, "shop": secret} {
		r := a.as(credential, "POST", "/intents", body("payment"))
		a.want(r, 201, "")
		if r.Body["application_id"] != a.application || r.Body["state"] != "created" {
			t.Fatal(name, r.Body)
		}
		made[name] = r
		id := r.Body["id"].(string)
		a.want(a.as(credential, "GET", "/intents/"+id, ""), 200, "")
		c.want(c.do("sandbox_operator", "POST", "/intents/"+id+"/simulate-confirm", ""), 200, "")
		refund := a.as(credential, "POST", "/intents", refundBody(id, "100"))
		a.want(refund, 201, "")
		if refund.Body["state"] != "approval_pending" {
			t.Fatal(name, "a person approves a refund, whoever asks", refund.Body)
		}
		a.want(a.as(credential, "POST", "/intents/"+refund.Body["id"].(string)+"/approve", `{"reason":"ok"}`), 403, "forbidden")
		a.want(a.as(credential, "POST", "/intents", body("transfer")), 403, "forbidden")
		a.want(a.as(credential, "POST", "/accounts", accountBody("personal", "")), 201, "")
		a.want(a.as(credential, "POST", "/accounts", accountBody("treasury", "")), 403, "forbidden")
		a.want(a.as(credential, "GET", "/team", ""), 403, "forbidden")
		a.want(a.as(credential, "POST", "/applications", `{"value":"x"}`), 403, "forbidden")
	}
	if len(made["app"].Body) != len(made["shop"].Body) {
		t.Fatal("the answers differ", made)
	}
	// The same request again is the same payment, also after the app changed its secret.
	key, in := testdb.Key(), body("payment")
	first := a.as(pass, "POST", "/intents", in, "Idempotency-Key", key)
	a.renew()
	again := a.as(a.pass(""), "POST", "/intents", in, "Idempotency-Key", key)
	a.want(again, 200, "")
	if first.Body["id"] != again.Body["id"] {
		t.Fatal(first.Body, again.Body)
	}
}

func TestAnAppCanDoOnlyWhatItMay(t *testing.T) {
	s := newSite(t, "staging")
	a := s.connect("read", "payments", "people")
	read := a.pass("read")
	a.want(a.as(read, "GET", "/intents", ""), 200, "")
	a.want(a.as(read, "POST", "/intents", body("payment")), 403, "forbidden")
	a.want(a.as(read, "GET", "/people?subject_ref=x", ""), 403, "forbidden")
	a.want(a.as(a.pass("people"), "GET", "/intents", ""), 403, "forbidden")
	a.want(a.as(a.pass(""), "POST", "/app-events", "{}"), 403, "forbidden")
	a.token("invalid_scope", "grant_type", "client_credentials", "scope", "events")
	a.token("invalid_scope", "grant_type", "client_credentials", "scope", "read sign_in")
	a.token("invalid_client", "grant_type", "client_credentials", "client_secret", store.AppSecretPrefix+store.NewSecret())
	a.token("invalid_client", "grant_type", "client_credentials", "client_secret", "x")
	a.token("invalid_client", "grant_type", "client_credentials", "client_id", "nobody")
	a.token("unsupported_grant_type", "grant_type", "password")
	s.want(s.send("POST", "/v1/oauth/token", `{}`, "Origin", ""), 400, "")

	other := s.connect("read")
	a.want(a.send("GET", "/v1/merchants/"+other.shop.ID+"/intents", "", "Authorization", "Bearer "+read), 401, "unauthenticated")
	a.want(a.as(read[:len(read)-1]+map[bool]string{true: "B", false: "A"}[read[len(read)-1] == 'A'], "GET", "/intents", ""), 401, "unauthenticated")
	a.want(a.send("GET", "/v1/oauth/userinfo", "", "Authorization", "Bearer "+read), 401, "unauthenticated") // it speaks for no person

	// What the app may do now counts, also for a pass from before.
	all := a.pass("")
	a.set("read")
	a.want(a.as(all, "POST", "/intents", body("payment")), 403, "forbidden")
	a.want(a.as(all, "GET", "/intents", ""), 200, "")
	s.exec("update cufs.app_tokens set expires_at=now() where token_hash=$1", store.Digest(all))
	a.want(a.as(all, "GET", "/intents", ""), 401, "unauthenticated")

	r := httptest.NewRequest("POST", "/v1/oauth/token", strings.NewReader("grant_type=client_credentials"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth(a.code, a.secret)
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), a.shop.ID) {
		t.Fatal(w.Code, w.Body)
	}

	old := a
	a.renew()
	old.pass("") // works one more day
	s.exec("update cufs.app_secrets set expires_at=now() where secret_hash=$1", store.Digest(old.secret))
	old.token("invalid_client", "grant_type", "client_credentials")
	ended := a.pass("")
	form := url.Values{"client_id": {a.code}, "client_secret": {a.secret}, "token": {ended}}.Encode()
	a.want(a.send("POST", "/v1/oauth/revoke", form, "Content-Type", "application/x-www-form-urlencoded"), 200, "")
	a.want(a.as(ended, "GET", "/intents", ""), 401, "unauthenticated")

	last := a.pass("")
	m := store.Merchants{Pool: s.admin}
	if e := m.StopApp(context.Background(), a.code); e != nil {
		t.Fatal(e)
	}
	a.want(a.as(last, "GET", "/intents", ""), 401, "unauthenticated")
	a.token("invalid_client", "grant_type", "client_credentials")
	if e := m.StopApp(context.Background(), a.code); e != store.ErrAppMissing {
		t.Fatal(e)
	}
	var kept int
	if e := s.admin.QueryRow(context.Background(), "select count(*) from cufs.app_secrets x where strpos(x::text,$1)>0", a.secret[8:]).Scan(&kept); e != nil || kept != 0 {
		t.Fatal("a secret is stored", e)
	}
}

func TestOnePersonInManyApps(t *testing.T) {
	s := newSite(t, "staging")
	health, trips := s.connect("sign_in", "people"), s.connect("sign_in")
	email := newEmail()
	// Somebody who only wants to use the apps: an account, and no shop.
	s.want(s.send("POST", "/v1/auth/sign-up", `{"business_name":"Shop","personal":true,"email":"`+email+`","password":"`+goodPassword+`"}`), 422, "invalid_business_name")
	s.want(s.send("POST", "/v1/auth/sign-up", `{"personal":true,"email":"`+email+`","password":"`+goodPassword+`"}`), 200, "")
	s.want(s.confirm(s.emailed(email), goodPassword), 200, "")
	if m := s.send("GET", "/v1/me/merchants", ""); len(m.Body["items"].([]any)) != 0 {
		t.Fatal(m.Body)
	}

	asked := s.send("GET", "/v1/oauth/authorise?"+health.ask(testdb.Key()+testdb.Key()), "")
	s.want(asked, 200, "")
	if fmt.Sprintln(asked.Body["name"], asked.Body["returns_to"], asked.Body["shares"], asked.Body["shared_before"]) != "HealthNet health.example.test [openid email] []\n" {
		t.Fatal(asked.Body)
	}
	in := health.signsIn("", s, "subject_ref", "user-1")
	who := s.claims(in["id_token"].(string))
	if who["iss"] != "https://api.example.test" || who["aud"] != health.code || who["email"] != email || who["nonce"] != "n-1" || who["exp"].(float64)-who["iat"].(float64) != 900 || who["auth_time"] == nil {
		t.Fatal(who)
	}
	holder := func(token string) response {
		return s.send("GET", "/v1/oauth/userinfo", "", "Authorization", "Bearer "+token)
	}
	h := holder(in["access_token"].(string))
	s.want(h, 200, "")
	if h.Body["sub"] != who["sub"] || h.Body["email"] != email {
		t.Fatal(h.Body)
	}
	if again := s.claims(health.signsIn("", s)["id_token"].(string)); again["sub"] != who["sub"] {
		t.Fatal("the app would take the same person for somebody else")
	}
	elsewhere := s.claims(trips.signsIn("", s)["id_token"].(string))
	if elsewhere["sub"] == who["sub"] {
		t.Fatal("two apps can compare their people")
	}
	var people int
	if e := s.admin.QueryRow(context.Background(), "select count(distinct person_id) from cufs.app_people where id in ($1,$2)", who["sub"], elsewhere["sub"]).Scan(&people); e != nil || people != 1 {
		t.Fatal("not one person", people, e)
	}
	// Its pass is only about the person. It opens nothing of the shop.
	health.want(health.as(in["access_token"].(string), "GET", "/people?subject_ref=user-1", ""), 401, "unauthenticated")

	mine := s.send("GET", "/v1/me/apps", "")
	if len(mine.Body["items"].([]any)) != 2 {
		t.Fatal(mine.Body)
	}
	s.want(s.send("POST", "/v1/me/apps/"+health.code+"/disconnect", "{}"), 200, "")
	s.want(s.send("POST", "/v1/me/apps/"+health.code+"/disconnect", "{}"), 404, "not_found")
	s.want(holder(in["access_token"].(string)), 401, "unauthenticated")
	p := health.as(health.pass(""), "GET", "/people?subject_ref=user-1", "")
	health.want(p, 200, "")
	if p.Body["id"] != who["sub"] || p.Body["connected"] != false || strings.Contains(fmt.Sprint(p.Body), email) {
		t.Fatal(p.Body)
	}
	if back := s.claims(health.signsIn("", s)["id_token"].(string)); back["sub"] != who["sub"] {
		t.Fatal(back)
	}
}

func TestAnAppsPersonSignsInLater(t *testing.T) {
	s := newSite(t, "staging")
	a := s.connect("sign_in", "people")
	pass := a.pass("")
	put := func(subject, roles string) response {
		return a.as(pass, "POST", "/people", `{"subject_ref":"`+subject+`","roles":[`+roles+`]}`)
	}
	made := put("doc-7", `"doctor"`)
	a.want(made, 201, "")
	same := put("doc-7", `"doctor","customer"`)
	a.want(same, 200, "")
	if made.Body["id"] != same.Body["id"] || fmt.Sprint(same.Body["roles"]) != "[customer doctor]" || same.Body["connected"] != false {
		t.Fatal(made.Body, same.Body)
	}
	a.want(a.as(pass, "GET", "/people/"+made.Body["id"].(string), ""), 200, "")
	for _, bad := range []response{put("ada@example.test", `"doctor"`), put("Ada Obi", `"doctor"`), put("doc-8", `"wizard"`), put("doc-8", ""), put("doc-8", `"doctor","doctor"`)} {
		a.want(bad, 422, "invalid_person")
	}
	a.want(a.as(pass, "POST", "/people", `{"subject_ref":"doc-9","roles":["doctor"],"diagnosis":"x"}`), 400, "invalid_json")
	a.want(a.as(pass, "GET", "/people?subject_ref=nobody", ""), 404, "person_not_found")
	other := s.connect("people")
	other.want(other.as(other.pass(""), "GET", "/people/"+made.Body["id"].(string), ""), 404, "person_not_found")

	s.user()
	if got := s.claims(a.signsIn("", s, "subject_ref", "doc-7")["id_token"].(string)); got["sub"] != made.Body["id"] {
		t.Fatal("the doctor became a second person", got)
	}
	if p := a.as(pass, "GET", "/people?subject_ref=doc-7", ""); p.Body["connected"] != true || fmt.Sprint(p.Body["roles"]) != "[customer doctor]" {
		t.Fatal(p.Body)
	}
	a.signsIn("subject_taken", s, "subject_ref", "doc-8") // this person is doc-7
	stranger := s.other()
	stranger.user()
	a.signsIn("subject_taken", stranger, "subject_ref", "doc-7") // and nobody else is
	a.signsIn("invalid_request", stranger, "subject_ref", "a b")
	a.signsIn("", stranger, "subject_ref", "doc-8")
}

func TestASignInCannotBeStolen(t *testing.T) {
	s := newSite(t, "staging")
	a, other := s.connect("sign_in"), s.connect("sign_in")
	verifier := testdb.Key() + testdb.Key()
	s.want(s.send("GET", "/v1/oauth/authorise?"+a.ask(verifier), ""), 401, "unauthenticated")
	email := s.user()
	for _, bad := range [][]string{{"redirect_uri", "https://evil.example/back"}, {"redirect_uri", back + "&x=1"}, {"client_id", "nobody"}, {"response_type", "token"}, {"code_challenge_method", "plain"},
		{"code_challenge", "short"}, {"scope", "email"}, {"nonce", strings.Repeat("x", 201)}} {
		request := a.ask(verifier, bad...)
		b, _ := json.Marshal(map[string]any{"request": request, "allow": true})
		s.want(s.send("GET", "/v1/oauth/authorise?"+request, ""), 422, "invalid_sign_in_request")
		s.want(s.send("POST", "/v1/oauth/authorise", string(b)), 422, "invalid_sign_in_request")
		b, _ = json.Marshal(map[string]any{"request": request, "allow": false})
		s.want(s.send("POST", "/v1/oauth/authorise", string(b)), 422, "invalid_sign_in_request")
	}
	b, _ := json.Marshal(map[string]any{"request": a.ask(verifier), "allow": false})
	no := s.send("POST", "/v1/oauth/authorise", string(b))
	s.want(no, 200, "")
	if to := no.Body["redirect_to"].(string); !strings.Contains(to, "error=access_denied") || strings.Contains(to, "code=") {
		t.Fatal(to)
	}
	swap := func(who connected, wrong, code string, more ...string) map[string]any {
		return who.token(wrong, append([]string{"grant_type", "authorization_code", "code", code, "redirect_uri", back, "code_verifier", verifier}, more...)...)
	}
	code := s.allow(a.ask(verifier))
	swap(other, "invalid_grant", code)
	swap(a, "invalid_grant", code, "code_verifier", testdb.Key()+testdb.Key())
	swap(a, "invalid_grant", code, "redirect_uri", "https://health.example.test/other")
	swap(a, "invalid_client", code, "client_secret", other.secret)
	first := swap(a, "", code)["access_token"].(string)
	s.want(s.send("GET", "/v1/oauth/userinfo", "", "Authorization", "Bearer "+first), 200, "")
	swap(a, "invalid_grant", code) // works once, and a second try ends what the first one gave
	s.want(s.send("GET", "/v1/oauth/userinfo", "", "Authorization", "Bearer "+first), 401, "unauthenticated")

	late := s.allow(a.ask(verifier))
	s.exec("update cufs.app_codes set expires_at=now() where code_hash=$1", store.Digest(late))
	swap(a, "invalid_grant", late)
	gone := s.allow(a.ask(verifier))
	s.exec("update cufs.accounts set active=false where email=$1", email)
	swap(a, "invalid_grant", gone)

	d := s.send("GET", "/.well-known/openid-configuration", "")
	s.want(d, 200, "")
	if d.Body["issuer"] != "https://api.example.test" || d.Body["authorization_endpoint"] != origin+"/authorise" {
		t.Fatal(d.Body)
	}
	// Two first sign-ins at once are still one person.
	s.want(s.signUp("Shop", newEmail(), goodPassword), 200, "")
	two := s.other()
	two.user()
	codes := []string{two.allow(a.ask(verifier)), two.allow(a.ask(verifier))}
	subs := make([]any, 2)
	var wait sync.WaitGroup
	for i := range codes {
		wait.Go(func() {
			subs[i] = two.claims(swap(a, "", codes[i])["id_token"].(string))["sub"]
		})
	}
	wait.Wait()
	if subs[0] != subs[1] {
		t.Fatal(subs)
	}
}

func (a connected) event(typ, reference string, version int, more map[string]any) string {
	v := map[string]any{"event_id": newID(), "event_type": typ, "schema_version": 1, "occurred_at": time.Now().UTC().Format(time.RFC3339), "producer": a.code, "tenant_ref": a.shop.ID,
		"jurisdiction": "NG", "entity_version": version, "payload": map[string]any{"reference": reference}}
	for k, x := range more {
		v[k] = x
	}
	b, _ := json.Marshal(v)
	return string(b)
}
func newID() string {
	b := sha256.Sum256([]byte(testdb.Key()))
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
func (a connected) report(pass, event string) response {
	a.t.Helper()
	return a.as(pass, "POST", "/app-events", event, "CosmicForge-Signature", webhook.SignApp([]byte(event), time.Now(), a.key))
}

func TestAppsReportWhatHappened(t *testing.T) {
	s := newSite(t, "local")
	a := s.connect("events", "payments", "people", "read")
	pass := a.pass("")
	pay := a.as(pass, "POST", "/intents", body("payment")).Body["id"].(string)
	person := a.as(pass, "POST", "/people", `{"subject_ref":"p-1","roles":["customer"]}`).Body["id"].(string)
	event := a.event("appointment.completed", "APT-1", 1, map[string]any{"intent_id": pay, "actor_ref": person, "correlation_id": newID()})
	got := a.report(pass, event)
	a.want(got, 202, "")
	if got.Body["state"] != "received" || got.Body["payment_id"] != pay || got.Body["reference"] != "APT-1" {
		t.Fatal(got.Body)
	}
	again := a.report(pass, event)
	a.want(again, 200, "")
	if again.Body["id"] != got.Body["id"] || again.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal(again.Body)
	}
	a.want(a.report(pass, strings.Replace(event, "APT-1", "APT-2", 1)), 409, "conflict")

	for _, bad := range []struct {
		change map[string]any
		code   int
		why    string
	}{
		{map[string]any{"payload": map[string]any{"reference": "APT-1", "diagnosis": "flu"}}, 400, "invalid_json"},
		{map[string]any{"notes": "flu"}, 400, "invalid_json"},
		{map[string]any{"payload": map[string]any{"reference": "Ada has the flu"}}, 422, "invalid_event"},
		{map[string]any{"event_id": "1"}, 422, "invalid_event"},
		{map[string]any{"entity_version": 0}, 422, "invalid_event"},
		{map[string]any{"leg_id": newID()}, 422, "invalid_event"},
		{map[string]any{"jurisdiction": "GB"}, 422, "invalid_event"},
		{map[string]any{"occurred_at": time.Now().Add(time.Hour).Format(time.RFC3339)}, 422, "invalid_event"},
		{map[string]any{"event_type": "appointment.diagnosed"}, 422, "unknown_event_type"},
		{map[string]any{"schema_version": 2}, 422, "unknown_event_type"},
		{map[string]any{"producer": "someone-else"}, 403, "forbidden"},
		{map[string]any{"tenant_ref": newID()}, 403, "forbidden"},
		{map[string]any{"intent_id": newID()}, 404, "payment_not_found"},
		{map[string]any{"actor_ref": newID()}, 404, "person_not_found"},
	} {
		if r := a.report(pass, a.event("appointment.completed", "APT-9", 1, bad.change)); r.Code != bad.code || r.Body["code"] != bad.why {
			t.Errorf("%v: %d %v", bad.change, r.Code, r.Body)
		}
	}
	// A payment of another application of the same shop, and a person of another app, are not this app's.
	elsewhere := client{t, a.h, a.shop}.do("maker", "POST", "/intents", body("payment")).Body["id"].(string)
	a.want(a.report(pass, a.event("appointment.completed", "APT-9", 1, map[string]any{"intent_id": elsewhere})), 404, "payment_not_found")
	b := s.connect("events", "people")
	theirs := b.as(b.pass(""), "POST", "/people", `{"subject_ref":"p-1","roles":["customer"]}`).Body["id"].(string)
	a.want(a.report(pass, a.event("appointment.completed", "APT-9", 1, map[string]any{"actor_ref": theirs})), 404, "person_not_found")

	fresh := a.event("order.delivered", "O-1", 1, nil)
	for name, signature := range map[string]string{"none": "", "another app": webhook.SignApp([]byte(fresh), time.Now(), b.key), "changed": webhook.SignApp([]byte(fresh+" "), time.Now(), a.key),
		"old": webhook.SignApp([]byte(fresh), time.Now().Add(-6*time.Minute), a.key), "nonsense": "t=1,ed25519=x"} {
		if r := a.as(pass, "POST", "/app-events", fresh, "CosmicForge-Signature", signature); r.Code != 401 || r.Body["code"] != "invalid_signature" {
			t.Error(name, r.Code, r.Body)
		}
	}
	long := a.event("order.delivered", "O-1", 1, map[string]any{"notes": strings.Repeat("x", 9000)})
	a.want(a.report(pass, long), 413, "body_too_large")

	for path, total := range map[string]float64{"/app-events": 1, "/app-events?payment=" + pay: 1, "/app-events?handled=received&reference=APT-1": 1, "/app-events?reference=APT-9": 0, "/app-outcomes?payment=" + pay: 0} {
		r := a.as(pass, "GET", path, "")
		a.want(r, 200, "")
		if r.Body["total"] != total {
			t.Errorf("%s: %v", path, r.Body)
		}
	}
	a.want(a.as(pass, "GET", "/app-events?handled=maybe", ""), 400, "invalid_filter")
	if types := a.as(pass, "GET", "/app-event-types", ""); len(types.Body["items"].([]any)) != 10 {
		t.Fatal(types.Body)
	}
}

func TestAppRolePermissions(t *testing.T) {
	c := setup(t)
	text := func(s string) func() string { return func() string { return s } }
	c.everyRole([]access{
		{"GET", text("/app-event-types"), text(""), 200, testdb.Roles},
		{"GET", text("/app-events"), text(""), 200, testdb.Roles},
		{"GET", text("/app-outcomes"), text(""), 200, testdb.Roles},
		{"POST", text("/app-events"), text("{}"), 0, nil},
		{"POST", text("/people"), text("{}"), 0, nil},
		{"GET", text("/people?subject_ref=x"), text(""), 0, nil},
		{"GET", text("/people/11111111-1111-4111-8111-111111111111"), text(""), 0, nil},
	})
	secret, _ := c.newKey(c.app("Server"), "secret", "Server")
	c.want(c.with(secret, "POST", "/app-events", "{}"), 403, "forbidden")
	c.want(c.with(secret, "POST", "/people", "{}"), 403, "forbidden")
}

// While the main key changes, apps find both keys, the one in use first; a new link and a new secret come from the new one.
func TestAppsKnowBothKeysDuringAChange(t *testing.T) {
	s := newSite(t, "local")
	k := s.send("GET", "/v1/oauth/keys", "").Body["keys"].([]any)
	if len(k) != 1 {
		t.Fatal(k)
	}
	old := testdb.Steps()
	both, e := secondstep.New("another key that is only for the tests", "a key that is only for the tests")
	if e != nil {
		t.Fatal(e)
	}
	second := newSite(t, "local", func(x *api.Service) { x.Accounts.Steps, x.Finance.MainKey = both, both })
	w := second.send("GET", "/v1/oauth/keys", "").Body["keys"].([]any)
	if len(w) != 2 {
		t.Fatal(w)
	}
	now, before := w[0].(map[string]any), w[1].(map[string]any)
	if before["kid"] != k[0].(map[string]any)["kid"] || now["kid"] == before["kid"] || before["x"] != base64.RawURLEncoding.EncodeToString(old.IdentityKeys()[0]) {
		t.Fatal(w)
	}
	// Somebody whose code was emailed by a worker that still uses the old key gets in.
	email := second.person()
	c := second.password(email, "email")
	second.want(second.enter(c, second.codeFor(c), false), 200, "")
}
