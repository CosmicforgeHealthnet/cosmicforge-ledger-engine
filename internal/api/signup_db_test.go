package api_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func (s *site) signUp(name, email, password string) response {
	return s.send("POST", "/v1/auth/sign-up", jsonBody("business_name", name, "email", email, "password", password))
}

// emailed does the worker's part: it gives the newest sign-up for this email a code.
func (s *site) emailed(email string) string {
	s.t.Helper()
	code := store.NewSecret()
	var ok bool
	if e := s.admin.QueryRow(context.Background(), "select cufs.email_sign_up_code((select id from cufs.sign_ups where email=$1 order by created_at desc limit 1),$2)", email, store.Digest(code)).Scan(&ok); e != nil || !ok {
		s.t.Fatal("no code", ok, e)
	}
	return code
}
func (s *site) confirm(code, password string) response {
	r := s.send("POST", "/v1/auth/confirm", jsonBody("code", code, "password", password))
	for _, c := range (&http.Response{Header: r.Header}).Cookies() {
		if strings.HasSuffix(c.Name, "cf_session") {
			s.cookie = c
		} else {
			s.device = c
		}
	}
	return r
}
func newEmail() string { return strings.ToLower(testdb.Key()) + "@example.test" }

func TestSignUpOpensAnOwnShop(t *testing.T) {
	s := newSite(t, "staging")
	email := newEmail()
	s.want(s.signUp("  Ada   Stores ", strings.ToUpper(email), goodPassword), 200, "")
	s.want(s.signIn(email, goodPassword), 401, "wrong_login") // nothing exists yet
	code := s.emailed(email)

	s.want(s.confirm(code, "not the password"), 422, "wrong_password") // someone else's sign-up cannot be confirmed
	s.want(s.confirm(store.NewSecret(), goodPassword), 422, "code_invalid")
	s.want(s.confirm("short", goodPassword), 422, "code_invalid")
	in := s.confirm(code, goodPassword)
	s.want(in, 200, "")
	if in.Body["email"] != email || s.cookie == nil || !s.cookie.HttpOnly {
		t.Fatal(in.Body)
	}
	r := s.send("GET", "/v1/me/merchants", "")
	items := r.Body["items"].([]any)
	if len(items) != 1 {
		t.Fatal(r.Body)
	}
	shop := items[0].(map[string]any)
	if shop["name"] != "Ada Stores" || shop["role"] != "owner" {
		t.Fatal(shop)
	}
	s.want(s.send("POST", "/v1/merchants/"+shop["merchant_id"].(string)+"/intents", body("payment"), "Idempotency-Key", testdb.Key()), 201, "")
	foreign := testdb.NewTenant(t, s.admin)
	s.want(s.send("GET", "/v1/merchants/"+foreign.ID+"/intents", ""), 401, "unauthenticated")

	s.want(s.other().confirm(code, goodPassword), 422, "code_invalid") // works once
	s.want(s.signIn(email, goodPassword), 200, "")
	var events, audit string
	var waiting int
	ctx := context.Background()
	if e := s.admin.QueryRow(ctx, "select string_agg(v.action,',' order by v.happened_at,v.action) from cufs.account_events v join cufs.accounts a on a.id=v.account_id where a.email=$1", email).Scan(&events); e != nil || events != "account_created,signed_in,signed_in" {
		t.Error(events, e) // the first device is not news
	}
	tx, e := s.admin.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if e = store.Scope(ctx, tx, shop["merchant_id"].(string)); e != nil {
		t.Fatal(e)
	}
	if e = tx.QueryRow(ctx, "select actor||' '||action from cufs.audit_events where action like 'merchant.%'").Scan(&audit); e != nil || audit != in.Body["actor"].(string)+" merchant.created by sign-up" {
		t.Error(audit, e)
	}
	if e = s.admin.QueryRow(ctx, "select count(*) from cufs.sign_ups where email=$1 and password_hash is not null", email).Scan(&waiting); e != nil || waiting != 0 {
		t.Error("a copy of the password is still waiting", waiting, e)
	}
}

func TestSignUpRevealsNothingAndChangesNothingForExistingAccounts(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	known, disabled := s.person(), s.person()
	if e := store.Disable(ctx, s.admin, disabled); e != nil {
		t.Fatal(e)
	}
	fresh := newEmail()
	for _, email := range []string{fresh, known, disabled} {
		r := s.signUp("Shop", email, "another long phrase")
		s.want(r, 200, "")
		if len(r.Body) != 1 || r.Body["status"] != "requested" {
			t.Fatal(r.Body)
		}
	}
	for _, email := range []string{known, disabled} {
		var ok bool
		if e := s.admin.QueryRow(ctx, "select bool_or(cufs.email_sign_up_code(id,$2)) from cufs.sign_ups where email=$1", email, store.Digest(store.NewSecret())).Scan(&ok); e != nil || ok {
			t.Fatal("an existing account got a sign-up link", ok, e)
		}
	}
	s.want(s.signIn(known, goodPassword), 200, "")
	s.want(s.other().signIn(disabled, "another long phrase"), 401, "wrong_login")
}

func TestSignUpRefusesBadInputAndFloods(t *testing.T) {
	s := newSite(t, "local")
	for range 12 { // correcting a form does not use up the tries
		s.want(s.signUp("", newEmail(), goodPassword), 422, "invalid_business_name")
	}
	s.want(s.signUp(strings.Repeat("a", 121), newEmail(), goodPassword), 422, "invalid_business_name")
	s.want(s.signUp("Ada\u202eStores", newEmail(), goodPassword), 422, "invalid_business_name")
	s.want(s.signUp("Shop", "nonsense", goodPassword), 422, "invalid_email")
	s.want(s.signUp("Shop", newEmail(), "password1234"), 422, "weak_password")
	s.want(s.send("POST", "/v1/auth/sign-up", `{"business_name":"a","email":"a@b.co","password":"x","role":"owner"}`), 400, "invalid_json")

	email := newEmail()
	for range 3 {
		x := s.other()
		x.want(x.signUp("Shop", email, goodPassword), 200, "")
	}
	x := s.other()
	x.want(x.signUp("Shop", email, goodPassword), 429, "too_many_attempts")
	for range 10 {
		s.want(s.signUp("Shop", newEmail(), goodPassword), 200, "")
	}
	s.want(s.signUp("Shop", newEmail(), goodPassword), 429, "too_many_attempts")

	// A stolen link does not allow unlimited password guesses.
	code := s.emailed(email)
	for range 5 {
		y := s.other()
		y.want(y.confirm(code, "wrong wrong wrong"), 422, "wrong_password")
	}
	y := s.other()
	y.want(y.confirm(code, goodPassword), 429, "too_many_attempts")
}

func TestSignUpLinksEnd(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	old := newEmail()
	s.want(s.signUp("Shop", old, goodPassword), 200, "")
	code := s.emailed(old)
	if _, e := s.admin.Exec(ctx, "update cufs.sign_ups set created_at=now()-interval '25 hours' where email=$1", old); e != nil {
		t.Fatal(e)
	}
	s.want(s.confirm(code, goodPassword), 422, "code_invalid")

	// Signed up twice, then both links used at the same moment: one account, one shop.
	email := newEmail()
	var codes []string
	for range 2 {
		s.want(s.signUp("Shop", email, goodPassword), 200, "")
		codes = append(codes, s.emailed(email))
	}
	codes = append(codes, codes[0], codes[1], codes[0], codes[1])
	var wg sync.WaitGroup
	got := make([]int, len(codes))
	for i, c := range codes {
		wg.Add(1)
		x := s.other()
		go func() { defer wg.Done(); got[i] = x.confirm(c, goodPassword).Code }()
	}
	wg.Wait()
	won := 0
	for _, c := range got {
		if c == 200 {
			won++
		} else if c != 422 {
			t.Fatal(got)
		}
	}
	var shops int
	if e := s.admin.QueryRow(ctx, "select count(*) from cufs.memberships m join cufs.accounts a on a.id::text=m.subject where a.email=$1", email).Scan(&shops); e != nil || won != 1 || shops != 1 {
		t.Fatal(got, shops, e)
	}
}

func TestTheAPICannotReadSignUps(t *testing.T) {
	for _, q := range []string{"select 1 from cufs.sign_ups", "select * from cufs.sign_up_notice(gen_random_uuid())", "select cufs.email_sign_up_code(gen_random_uuid(),'x')"} {
		if _, e := testdb.API(t).Exec(context.Background(), q); testdb.Code(e) != "42501" {
			t.Errorf("API: %s: %v", q, e)
		}
	}
	for _, q := range []string{"select 1 from cufs.sign_ups", "select * from cufs.open_sign_up('x')", "select cufs.confirm_sign_up('x')"} {
		if _, e := testdb.Worker(t).Exec(context.Background(), q); testdb.Code(e) != "42501" {
			t.Errorf("worker: %s: %v", q, e)
		}
	}
}
