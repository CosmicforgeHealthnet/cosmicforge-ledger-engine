package api_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/api"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/ratelimit"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

const goodPassword = "river stone lamp 42"

// site is our web app in one person's browser: it keeps the session cookie and has its own address.
type site struct {
	t       *testing.T
	h       http.Handler
	admin   *pgxpool.Pool
	address string
	cookie  *http.Cookie
	device  *http.Cookie
}

func randomAddress() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return fmt.Sprintf("10.%d.%d.%d", b[0], b[1], b[2])
}
func newSite(t *testing.T, environment string, change ...func(*api.Service)) *site {
	t.Helper()
	pool := testdb.API(t)
	limit, e := ratelimit.New(testdb.Env(t, "TEST_REDIS_URL"), "cufs:test")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = limit.Client.Close() })
	var tokens identity.Verifier
	if environment == "local" {
		tokens = identity.Local{Directory: store.Directory{Pool: pool}}
	}
	s := api.Service{
		Finance: testdb.Financial(t, pool), Auth: tokens, Accounts: testdb.Accounts(t, pool), Limit: limit,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: &telemetry.Metrics{}, Origin: origin, APIOrigin: "https://api.example.test", Environment: environment,
	}
	for _, c := range change {
		c(&s)
	}
	return &site{t: t, h: s.Handler(), admin: testdb.Migrator(t), address: randomAddress()}
}
func (s *site) other() *site {
	return &site{t: s.t, h: s.h, admin: s.admin, address: randomAddress()}
}

// send does what a browser does. Headers are key, value pairs; an empty value removes the header.
func (s *site) send(method, path, body string, headers ...string) response {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Origin", origin)
	r.Header.Set("X-Forwarded-For", s.address)
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	if s.cookie != nil {
		r.AddCookie(s.cookie)
	}
	if s.device != nil {
		r.AddCookie(s.device)
	}
	for i := 0; i < len(headers); i += 2 {
		if r.Header.Del(headers[i]); headers[i+1] != "" {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, r)
	out := response{Code: w.Code, Header: w.Header()}
	if e := json.Unmarshal(w.Body.Bytes(), &out.Body); e != nil {
		s.t.Error(e)
	}
	return out
}
func (s *site) want(r response, code int, problem string) {
	s.t.Helper()
	got, _ := r.Body["code"].(string)
	if r.Code != code || got != problem {
		s.t.Fatalf("got %d %v, want %d %q", r.Code, r.Body, code, problem)
	}
}
func jsonBody(pairs ...string) string {
	m := map[string]string{}
	for i := 0; i < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	b, _ := json.Marshal(m)
	return string(b)
}
func (s *site) invite(email string) string {
	s.t.Helper()
	x, e := store.Invite(context.Background(), s.admin, email)
	if e != nil {
		s.t.Fatal(e)
	}
	return x.Code
}
func (s *site) choose(code, password string) response {
	return s.send("POST", "/v1/auth/password", jsonBody("code", code, "password", password))
}

// person creates an account that has a password.
func (s *site) person() string {
	s.t.Helper()
	email := strings.ToLower(testdb.Key()) + "@example.test"
	s.want(s.other().choose(s.invite(email), goodPassword), 200, "")
	return email
}

// keep stores the cookies of an answer, as a browser does.
func (s *site) keep(r response) {
	for _, c := range (&http.Response{Header: r.Header}).Cookies() {
		if strings.HasSuffix(c.Name, "cf_session") {
			s.cookie = c
		} else {
			s.device = c
		}
	}
}

// signIn gives the password and, when that is right, the emailed code.
func (s *site) signIn(email, password string) response {
	r := s.send("POST", "/v1/auth/sign-in", jsonBody("email", email, "password", password))
	if c, ok := r.Body["challenge"].(string); ok {
		return s.enter(c, s.codeFor(c), false)
	}
	s.keep(r)
	return r
}

func TestSignInAndUseTheAPI(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	in := s.signIn("  "+strings.ToUpper(email)+" ", goodPassword) // typed differently, same address
	s.want(in, 200, "")
	if len(s.cookie.Value) != store.SecretLength || strings.Contains(fmt.Sprint(in.Body), s.cookie.Value) {
		t.Fatal("the session token must be only in the cookie")
	}
	if in.Header.Get("Access-Control-Allow-Credentials") != "true" || in.Header.Get("Cache-Control") != "no-store" {
		t.Fatal(in.Header)
	}
	who := s.send("GET", "/v1/auth/session", "")
	s.want(who, 200, "")
	if who.Body["email"] != email || who.Body["actor"] != in.Body["actor"] {
		t.Fatal(who.Body)
	}

	// The account has no merchant until an operator gives it one.
	if r := s.send("GET", "/v1/me/merchants", ""); r.Code != 200 || len(r.Body["items"].([]any)) != 0 {
		t.Fatal(r)
	}
	m := store.Merchants{Pool: s.admin}
	shop, e := m.Create(context.Background(), "Ada Stores", email)
	if e != nil {
		t.Fatal(e)
	}
	foreign := testdb.NewTenant(t, s.admin)
	r := s.send("GET", "/v1/me/merchants", "")
	if items := r.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["merchant_id"] != shop.ID {
		t.Fatal(r)
	}
	path := "/v1/merchants/" + shop.ID + "/intents"
	made := s.send("POST", path, body("payment"), "Idempotency-Key", testdb.Key())
	s.want(made, 201, "")
	if made.Body["created_by"] != who.Body["actor"] {
		t.Fatal("the record does not name this person", made.Body)
	}
	s.want(s.send("GET", "/v1/merchants/"+foreign.ID+"/intents", ""), 401, "unauthenticated")

	// A cookie never helps a request that brings its own, wrong, login.
	s.want(s.send("GET", path, "", "Authorization", "Bearer wrong"), 401, "unauthenticated")

	// Outside a developer's computer there are no bearer tokens at all.
	staging := newSite(t, "staging")
	staging.want(staging.send("GET", path, "", "Authorization", "Bearer "+foreign.Tokens["owner"]), 401, "unauthenticated")

	stolen := s.other()
	stolen.cookie = s.cookie
	out := s.send("POST", "/v1/auth/sign-out", "{}")
	s.want(out, 200, "")
	if c := out.Header.Get("Set-Cookie"); !strings.Contains(c, "Max-Age=0") {
		t.Fatal(c)
	}
	stolen.want(stolen.send("GET", path, ""), 401, "unauthenticated")
}

func TestCookieIsProtected(t *testing.T) {
	s := newSite(t, "staging")
	email := s.person()
	c := s.signIn(email, goodPassword).Header.Get("Set-Cookie")
	for _, part := range []string{"__Host-cf_session=", "Path=/", "HttpOnly", "Secure", "SameSite=Strict"} {
		if !strings.Contains(c, part) {
			t.Errorf("cookie has no %s", part)
		}
	}
	if strings.Contains(c, "Domain") {
		t.Error("other sites on our domain would receive the cookie")
	}
	// Other sites cannot act with the cookie that the browser attaches.
	s.want(s.send("POST", "/v1/auth/sign-out", "{}", "Origin", ""), 403, "origin_required")
	s.want(s.send("POST", "/v1/auth/sign-out", "{}", "Origin", "https://evil.example"), 403, "origin_not_allowed")
	s.want(s.send("GET", "/v1/auth/session", "", "Origin", "https://evil.example"), 403, "origin_not_allowed")
	s.want(s.send("POST", "/v1/auth/sign-in", jsonBody("email", email, "password", goodPassword), "Content-Type", "text/plain", "Origin", ""), 415, "json_required")
	s.want(s.send("GET", "/v1/auth/session", ""), 200, "")
}

func TestWrongLoginsAreLimitedAndRevealNothing(t *testing.T) {
	s := newSite(t, "local")
	known, unknown := s.person(), strings.ToLower(testdb.Key())+"@example.test"
	invited := strings.ToLower(testdb.Key()) + "@example.test"
	s.invite(invited) // has no password yet
	for _, email := range []string{known, unknown, invited} {
		for range 5 {
			// Each guess comes from another address; the limit follows the account.
			x := s.other()
			x.want(x.signIn(email, "not the password"), 401, "wrong_login")
		}
		x := s.other()
		r := x.signIn(email, goodPassword)
		x.want(r, 429, "too_many_attempts")
		if r.Header.Get("Retry-After") != "900" || x.cookie != nil {
			t.Fatal(r.Header)
		}
	}
	// A correct password clears the count.
	again := s.person()
	for range 3 {
		for range 4 {
			x := s.other()
			x.want(x.signIn(again, "not the password"), 401, "wrong_login")
		}
		x := s.other()
		x.want(x.signIn(again, goodPassword), 200, "")
	}
	// One address trying many accounts is stopped too, whatever it claims to be.
	for i := range 50 {
		forged := fmt.Sprintf("1.2.3.%d, %s", i, s.address)
		s.want(s.send("POST", "/v1/auth/sign-in", jsonBody("email", strings.ToLower(testdb.Key())+"@example.test", "password", "x"), "X-Forwarded-For", forged), 401, "wrong_login")
	}
	s.want(s.signIn(again, goodPassword), 429, "too_many_attempts")
	x := s.other()
	x.want(x.signIn(again, goodPassword), 200, "")
}

func TestGuessingAtTheSameMomentDoesNotHelp(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		wg.Add(1)
		x := s.other()
		go func() { defer wg.Done(); codes[i] = x.signIn(email, "not the password").Code }()
	}
	wg.Wait()
	tried := 0
	for _, c := range codes {
		if c == 401 {
			tried++
		} else if c != 429 {
			t.Fatal(codes)
		}
	}
	if tried != 5 {
		t.Fatalf("%d guesses were checked", tried)
	}
}

func TestChoosingAPassword(t *testing.T) {
	s := newSite(t, "local")
	email := strings.ToLower(testdb.Key()) + "@example.test"
	old := s.invite(email)
	code := s.invite(email) // a new code replaces the old one
	s.want(s.choose(old, goodPassword), 422, "code_invalid")
	s.want(s.choose("", goodPassword), 422, "code_invalid")
	s.want(s.choose(code, "password1234"), 422, "weak_password") // and the code is still good
	s.want(s.choose(code, goodPassword), 200, "")
	s.want(s.choose(code, "another long phrase"), 422, "code_invalid")
	s.want(s.signIn(email, goodPassword), 200, "")

	// A reset signs out everywhere and ends the old password.
	reset := s.invite(email)
	s.want(s.send("GET", "/v1/auth/session", ""), 200, "")
	x := s.other()
	x.want(x.choose(reset, "another long phrase"), 200, "")
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	x.want(x.signIn(email, goodPassword), 401, "wrong_login")
	x.want(x.signIn(email, "another long phrase"), 200, "")

	expired := s.invite(email)
	if _, e := s.admin.Exec(context.Background(), "update cufs.password_codes set expires_at=now() where code_hash=$1", testdb.Hash(expired)); e != nil {
		t.Fatal(e)
	}
	s.want(s.choose(expired, "yet another phrase"), 422, "code_invalid")

	// Two people using one code at the same moment: one wins.
	race := s.invite(email)
	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = s.choose(race, fmt.Sprintf("simultaneous phrase %d", i)).Code
		}()
	}
	wg.Wait()
	won := 0
	for _, c := range codes {
		if c == 200 {
			won++
		}
	}
	if won != 1 {
		t.Fatal(codes)
	}
}

func TestSessionsEnd(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	for _, change := range []string{"seen_at=now()-interval '31 minutes'", "expires_at=now()", "revoked_at=now()"} {
		s.want(s.signIn(email, goodPassword), 200, "")
		s.want(s.send("GET", "/v1/auth/session", ""), 200, "")
		if _, e := s.admin.Exec(context.Background(), "update cufs.sessions set "+change+" where token_hash=$1", testdb.Hash(s.cookie.Value)); e != nil {
			t.Fatal(e)
		}
		s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	}
	s.want(s.signIn(email, goodPassword), 200, "")
	if e := store.Disable(context.Background(), s.admin, email); e != nil {
		t.Fatal(e)
	}
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	s.want(s.signIn(email, goodPassword), 401, "wrong_login")
	if e := store.Disable(context.Background(), s.admin, email); e != store.ErrAccountNotFound {
		t.Fatal(e)
	}
	// Invited back: the old password stays dead.
	code := s.invite(email)
	s.want(s.signIn(email, goodPassword), 401, "wrong_login")
	s.want(s.choose(code, "a brand new phrase"), 200, "")
	s.want(s.signIn(email, "a brand new phrase"), 200, "")
}

// The API's database account can use the sign-in functions and nothing else; no secret is stored as it is.
func TestAccountSecretsAreKeptFromTheAPI(t *testing.T) {
	s := newSite(t, "local")
	ctx, pool := context.Background(), testdb.API(t)
	email := s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	for _, q := range []string{
		"select email from cufs.accounts", "select token_hash from cufs.sessions", "select code_hash from cufs.password_codes",
		"update cufs.accounts set active=true", "insert into cufs.accounts(email) values('x@example.test')", "select 1 from cufs.account_events",
	} {
		if _, e := pool.Exec(ctx, q); testdb.Code(e) != "42501" {
			t.Errorf("%s: %v", q, e)
		}
	}
	if _, e := store.Invite(ctx, pool, email); e == nil {
		t.Error("the API can make password codes")
	}
	if _, e := testdb.Worker(t).Exec(ctx, "select * from cufs.account_password($1)", email); testdb.Code(e) != "42501" {
		t.Error("the worker can read password hashes", e)
	}
	var plain, hashed int
	if e := s.admin.QueryRow(ctx, "select count(*) filter(where token_hash=$1),count(*) filter(where token_hash=$2) from cufs.sessions", s.cookie.Value, testdb.Hash(s.cookie.Value)).Scan(&plain, &hashed); e != nil || plain != 0 || hashed != 1 {
		t.Error("session token storage", plain, hashed, e)
	}
	var log string
	if e := s.admin.QueryRow(ctx, "select string_agg(v.action,',' order by v.happened_at) from cufs.account_events v join cufs.accounts a on a.id=v.account_id where a.email=$1", email).Scan(&log); e != nil || log != "account_invited,password_set,signed_in" {
		t.Error(log, e)
	}
}

func TestMembersByEmail(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	a, b := s.person(), s.person()
	m := store.Merchants{Pool: s.admin}
	if _, e := m.Create(ctx, "Shop", "nobody@example.test"); e != store.ErrAccountNotFound {
		t.Fatal(e)
	}
	if _, e := m.Create(ctx, "Shop", "12345"); e == nil {
		t.Fatal("something that is not an email was accepted")
	}
	x, e := m.Create(ctx, "Shop", a)
	if e != nil {
		t.Fatal(e)
	}
	if e = m.RemoveMember(ctx, x.ID, a); e != store.ErrLastOwner {
		t.Fatal(e)
	}
	if e = m.SetMember(ctx, x.ID, b, "checker"); e != nil {
		t.Fatal(e)
	}
	all, e := m.List(ctx)
	if e != nil {
		t.Fatal(e)
	}
	for _, y := range all {
		if y.ID == x.ID && (len(y.Members) != 2 || y.Members[0] != (store.Member{User: b, Role: "checker"}) || y.Members[1] != (store.Member{User: a, Role: "owner"})) {
			t.Fatal(y.Members)
		}
	}
}
