package api_test

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// enter answers a second step. Trust keeps this browser for 30 days.
func (s *site) enter(challenge, code string, trust bool) response {
	b, _ := json.Marshal(map[string]any{"challenge": challenge, "code": code, "trust": trust})
	r := s.send("POST", "/v1/auth/second-step", string(b))
	s.keep(r)
	return r
}

// codeFor is the code that the worker would put in the email.
func (s *site) codeFor(challenge string) string {
	s.t.Helper()
	var id string
	if e := s.admin.QueryRow(context.Background(), "select id::text from cufs.challenges where token_hash=$1", testdb.Hash(challenge)).Scan(&id); e != nil {
		s.t.Fatal(e)
	}
	return testdb.Steps().EmailCode(id)
}

// password does only the first half of signing in.
func (s *site) password(email, method string) string {
	s.t.Helper()
	r := s.send("POST", "/v1/auth/sign-in", jsonBody("email", email, "password", goodPassword))
	s.want(r, 200, "")
	if r.Body["method"] != method || r.Header.Get("Set-Cookie") != "" {
		s.t.Fatal(r)
	}
	return r.Body["challenge"].(string)
}

// stepUp does the second step again, with an emailed code.
func (s *site) stepUp() {
	s.t.Helper()
	r := s.send("POST", "/v1/me/second-step/begin", "{}")
	s.want(r, 200, "")
	c := r.Body["challenge"].(string)
	s.want(s.send("POST", "/v1/me/second-step", jsonBody("challenge", c, "code", s.codeFor(c))), 200, "")
}
func (s *site) exec(q string, args ...any) {
	s.t.Helper()
	if _, e := s.admin.Exec(context.Background(), q, args...); e != nil {
		s.t.Fatal(e)
	}
}

// stale makes the last second step of this session too old for important actions.
func (s *site) stale() {
	s.t.Helper()
	s.exec("update cufs.sessions set verified_at=now()-interval '6 minutes' where token_hash=$1", testdb.Hash(s.cookie.Value))
}
func (s *site) events(email, action string) (n int) {
	s.t.Helper()
	if e := s.admin.QueryRow(context.Background(), "select count(*) from cufs.account_events v join cufs.accounts a on a.id=v.account_id where a.email=$1 and v.action=$2", email, action).Scan(&n); e != nil {
		s.t.Fatal(e)
	}
	return n
}

// phone is an authenticator app. Each code is for the next time step, because a code works only once.
type phone struct {
	s      *site
	email  string
	secret []byte
}

func (p phone) code() string {
	p.s.t.Helper()
	p.s.exec("update cufs.authenticators set last_step=0 where account_id=(select id from cufs.accounts where email=$1)", p.email)
	return secondstep.Code(p.secret, secondstep.StepAt(time.Now()))
}
func (s *site) addPhone(email string) (phone, []string) {
	s.t.Helper()
	start := s.send("POST", "/v1/me/authenticator/start", "{}")
	s.want(start, 200, "")
	secret, e := base32.StdEncoding.DecodeString(start.Body["secret"].(string))
	if qr := start.Body["qr"].(map[string]any); e != nil || qr["size"].(float64) < 21 || !strings.HasPrefix(qr["path"].(string), "M0 0h1v1h-1z") {
		s.t.Fatal(e, qr["size"])
	}
	p := phone{s, email, secret}
	s.want(s.send("POST", "/v1/me/authenticator", jsonBody("code", "000")), 422, "code_wrong")
	done := s.send("POST", "/v1/me/authenticator", jsonBody("code", secondstep.Code(secret, secondstep.StepAt(time.Now()))))
	s.want(done, 200, "")
	codes := []string{}
	for _, c := range done.Body["backup_codes"].([]any) {
		codes = append(codes, c.(string))
	}
	return p, codes
}

func TestAPasswordAloneOpensNothing(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	c := s.password(email, "email")
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	// The challenge is not a session, and a made-up one is nothing.
	s.want(s.send("GET", "/v1/auth/session", "", "Cookie", "cf_session="+c), 401, "unauthenticated")
	s.want(s.enter(store.NewSecret(), "123456", false), 422, "code_ended")
	s.want(s.enter("", "123456", false), 422, "code_ended")
	s.want(s.enter(c, "", false), 422, "code_wrong")
	code := s.codeFor(c)
	s.want(s.enter(c, " "+code[:3]+" "+code[3:], false), 200, "")
	s.want(s.send("GET", "/v1/auth/session", ""), 200, "")
	s.want(s.other().enter(c, code, false), 422, "code_ended") // once only

	// The code of one challenge does not open another.
	x := s.other()
	second := x.password(email, "email")
	if code != x.codeFor(second) {
		x.want(x.enter(second, code, false), 422, "code_wrong")
	}
	x.exec("update cufs.challenges set created_at=now()-interval '11 minutes' where token_hash=$1", testdb.Hash(second))
	x.want(x.enter(second, x.codeFor(second), false), 422, "code_ended")
	x.want(x.send("POST", "/v1/auth/second-step/again", jsonBody("challenge", second)), 422, "code_ended")
}

func TestCodesCannotBeGuessed(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	c := s.password(email, "email")
	var wg sync.WaitGroup
	results := make([]string, 8)
	for i := range results {
		x := s.other()
		wg.Go(func() { results[i], _ = x.enter(c, "xxxxxx", false).Body["code"].(string) })
	}
	wg.Wait()
	wrong := strings.Count(strings.Join(results, " "), "code_wrong")
	if wrong != 5 {
		t.Fatal(results)
	}
	s.want(s.enter(c, s.codeFor(c), false), 422, "code_ended") // even the right code
	if n := s.events(email, "second_step_failed"); n != 1 {
		t.Fatal(n, "warnings")
	}
	// Starting again does not give endless guesses.
	s.want(s.other().enter(s.password(email, "email"), "xxxxxx", false), 422, "code_wrong")
	again := s.password(email, "email")
	for range 4 {
		s.want(s.other().enter(again, "xxxxxx", false), 422, "code_wrong")
	}
	s.want(s.other().enter(again, s.codeFor(again), false), 429, "too_many_attempts")
	// Nor does it send endless emails: the password was right five times, without a code.
	s.password(email, "email")
	s.password(email, "email")
	s.want(s.send("POST", "/v1/auth/sign-in", jsonBody("email", email, "password", goodPassword)), 429, "too_many_attempts")
}

func TestSendAgain(t *testing.T) {
	s := newSite(t, "local")
	c := s.password(s.person(), "email")
	for range 3 {
		s.want(s.send("POST", "/v1/auth/second-step/again", jsonBody("challenge", c)), 200, "")
	}
	s.want(s.send("POST", "/v1/auth/second-step/again", jsonBody("challenge", c)), 429, "too_many_attempts")
	s.want(s.send("POST", "/v1/auth/second-step/again", jsonBody("challenge", "x")), 422, "code_ended")
	s.want(s.enter(c, s.codeFor(c), false), 200, "")
}

func TestTrustedDevice(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	s.want(s.enter(s.password(email, "email"), "", false), 422, "code_wrong")
	c := s.password(email, "email")
	s.want(s.enter(c, s.codeFor(c), true), 200, "")
	trusted := func(want bool) {
		t.Helper()
		r := s.send("POST", "/v1/auth/sign-in", jsonBody("email", email, "password", goodPassword))
		s.want(r, 200, "")
		if (r.Body["email"] == email) != want {
			t.Fatal(r.Body, "want trusted", want)
		}
		s.keep(r)
	}
	trusted(true)
	// It does not stand in for the code before an important action, and helps no other person or browser.
	s.want(s.send("POST", "/v1/me/authenticator/start", "{}"), 403, "second_step_required")
	other := s.person()
	s.password(other, "email")
	s.other().password(email, "email")
	s.exec("update cufs.devices set trusted_until=now() where account_id=(select id from cufs.accounts where email=$1)", email)
	trusted(false)
	s.exec("update cufs.devices set trusted_until=now()+interval '1 day' where account_id=(select id from cufs.accounts where email=$1)", email)
	trusted(true)
	// A new password ends it.
	s.want(s.choose(s.invite(email), goodPassword), 200, "")
	trusted(false)
}

func TestAuthenticatorApp(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	s.stale()
	s.want(s.send("POST", "/v1/me/authenticator/start", "{}"), 403, "second_step_required")
	s.stepUp()
	s.want(s.send("POST", "/v1/me/backup-codes", "{}"), 403, "second_step_required") // nothing to back up yet
	pending := s.other().password(email, "email")
	p, backup := s.addPhone(email)
	if len(backup) != 10 {
		t.Fatal(backup)
	}
	s.want(s.other().enter(pending, s.codeFor(pending), false), 422, "code_ended") // started before the app
	state := s.send("GET", "/v1/me/security", "")
	if state.Body["method"] != "app" || state.Body["backup_codes"] != 10.0 || state.Body["since"] == nil {
		t.Fatal(state)
	}

	// Signing in: the app's code works once, the emailed one does not work at all.
	x := s.other()
	c := x.password(email, "app")
	x.want(x.send("POST", "/v1/auth/second-step/again", jsonBody("challenge", c)), 422, "code_ended")
	x.want(x.enter(c, x.codeFor(c), false), 422, "code_wrong")
	code := p.code()
	x.want(x.enter(c, code, false), 200, "")
	y := s.other()
	c = y.password(email, "app")
	y.want(y.enter(c, code, false), 422, "code_wrong")
	y.want(y.enter(c, strings.ToLower(backup[0]), false), 200, "") // the phone is lost
	z := s.other()
	c = z.password(email, "app")
	z.want(z.enter(c, backup[0], false), 422, "code_wrong")
	if n := s.events(email, "backup_code_used"); n != 1 {
		t.Fatal(n)
	}
	// Two people with one backup code: one wins.
	one, two := s.other(), s.other()
	a, b := one.password(email, "app"), two.password(email, "app")
	var wg sync.WaitGroup
	var got [2]int
	wg.Go(func() { got[0] = one.enter(a, backup[1], false).Code })
	wg.Go(func() { got[1] = two.enter(b, backup[1], false).Code })
	wg.Wait()
	if got[0]+got[1] != 200+422 {
		t.Fatal(got)
	}

	// The same for somebody who reads the app's code over the person's shoulder. Tried a few times, because
	// both must be checked at the same moment.
	for range 5 {
		one, two = s.other(), s.other()
		a, b = one.password(email, "app"), two.password(email, "app")
		code = p.code()
		wg.Go(func() { got[0] = one.enter(a, code, false).Code })
		wg.Go(func() { got[1] = two.enter(b, code, false).Code })
		wg.Wait()
		if got[0]+got[1] != 200+422 {
			t.Fatal(got)
		}
	}

	// New backup codes replace the old ones.
	fresh := s.send("POST", "/v1/me/backup-codes", "{}")
	s.want(fresh, 200, "")
	one = s.other()
	a = one.password(email, "app")
	one.want(one.enter(a, backup[2], false), 422, "code_wrong")
	one.want(one.enter(a, fresh.Body["backup_codes"].([]any)[0].(string), false), 200, "")

	// A new phone: the old one works until the new one is confirmed.
	q, _ := s.addPhone(email)
	two = s.other()
	b = two.password(email, "app")
	two.want(two.enter(b, p.code(), false), 422, "code_wrong")
	two.want(two.enter(b, q.code(), false), 200, "")

	s.stale()
	s.want(s.send("POST", "/v1/me/authenticator/remove", "{}"), 403, "second_step_required")
	begin := s.send("POST", "/v1/me/second-step/begin", "{}")
	if begin.Body["method"] != "app" {
		t.Fatal(begin)
	}
	s.want(s.send("POST", "/v1/me/second-step", jsonBody("challenge", begin.Body["challenge"].(string), "code", q.code())), 200, "")
	s.want(s.send("POST", "/v1/me/authenticator/remove", "{}"), 200, "")
	s.other().password(email, "email")
	if n := s.events(email, "authenticator_removed"); n != 1 {
		t.Fatal(n)
	}
}

func TestStepUpBelongsToItsSession(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	x := s.other()
	x.want(x.signIn(email, goodPassword), 200, "")
	s.stale()
	x.stale()
	r := s.send("POST", "/v1/me/second-step/begin", "{}")
	c := r.Body["challenge"].(string)
	x.want(x.send("POST", "/v1/me/second-step", jsonBody("challenge", c, "code", s.codeFor(c))), 422, "code_wrong")
	x.want(x.send("POST", "/v1/me/authenticator/start", "{}"), 403, "second_step_required")
	// It is not a way to sign in either.
	n := s.other()
	n.want(n.enter(c, s.codeFor(c), true), 422, "code_wrong")
	if n.cookie != nil {
		t.Fatal("a session was opened")
	}
	s.want(s.send("POST", "/v1/me/second-step", jsonBody("challenge", c, "code", s.codeFor(c))), 200, "")
	s.want(s.send("POST", "/v1/me/authenticator/start", "{}"), 200, "")
	// The secret that one session started cannot be finished by another.
	x.want(x.send("POST", "/v1/me/authenticator", jsonBody("code", "123456")), 422, "code_ended")
	// And a sign-in challenge is not a confirmation.
	c = s.other().password(email, "email")
	x.want(x.send("POST", "/v1/me/second-step", jsonBody("challenge", c, "code", s.codeFor(c))), 422, "code_wrong")
	for _, path := range []string{"/v1/me/second-step/begin", "/v1/me/second-step", "/v1/me/authenticator/start", "/v1/me/authenticator", "/v1/me/authenticator/remove", "/v1/me/backup-codes"} {
		n.want(n.send("POST", path, "{}"), 401, "unauthenticated")
		s.want(s.send("POST", path, "{}", "Origin", ""), 403, "origin_required")
	}
	n.want(n.send("GET", "/v1/me/security", ""), 401, "unauthenticated")
}

func TestMoneyNeedsARecentCode(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	email, checker := s.person(), s.person()
	m := store.Merchants{Pool: s.admin}
	shop, e := m.Create(ctx, "Ada Stores", email)
	if e == nil {
		e = m.SetMember(ctx, shop.ID, checker, "checker")
	}
	if e != nil {
		t.Fatal(e)
	}
	path := "/v1/merchants/" + shop.ID + "/intents"
	s.want(s.signIn(email, goodPassword), 200, "")
	s.stale()
	s.want(s.send("POST", path, body("payment"), "Idempotency-Key", testdb.Key()), 201, "") // asks nobody's money back
	banks, id := "/v1/merchants/"+shop.ID+"/settlement-accounts", "/00000000-0000-4000-8000-000000000000"
	s.want(s.send("POST", banks, bankBody()), 403, "second_step_required")
	s.want(s.send("POST", "/v1/merchants/"+shop.ID+"/settlements/simulate-pay", `{"amount_minor":"1"}`), 403, "second_step_required")
	s.want(s.send("POST", "/v1/merchants/"+shop.ID+"/disputes"+id+"/accept", "{}"), 403, "second_step_required")
	s.want(s.send("POST", banks+id+"/default", "{}"), 403, "second_step_required")
	s.want(s.send("POST", banks+"/requests"+id+"/approve", `{"reason":"ok"}`), 403, "second_step_required")
	s.want(s.send("POST", banks+"/requests"+id+"/reject", `{"reason":"ok"}`), 403, "second_step_required")
	key := testdb.Key()
	s.want(s.send("POST", path, body("transfer"), "Idempotency-Key", key), 403, "second_step_required")
	s.want(s.send("POST", path, refundBody(shop.ID, "100"), "Idempotency-Key", testdb.Key()), 403, "second_step_required")
	s.stepUp()
	testdb.Fund(t, s.admin, shop.ID, 2500)
	made := s.send("POST", path, body("transfer"), "Idempotency-Key", key) // the refused try did not use up the key
	s.want(made, 201, "")

	x := s.other()
	x.want(x.signIn(checker, goodPassword), 200, "")
	x.stale()
	for _, d := range []string{"approve", "reject"} {
		x.want(x.send("POST", path+"/"+made.Body["id"].(string)+"/"+d, jsonBody("reason", "checked")), 403, "second_step_required")
	}
	x.stepUp()
	x.want(x.send("POST", path+"/"+made.Body["id"].(string)+"/approve", jsonBody("reason", "checked")), 200, "")
}

func TestLostPhoneAndLostBackupCodes(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	email := s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	s.addPhone(email)
	if e := store.ResetSecondStep(ctx, s.admin, " "+strings.ToUpper(email)); e != nil {
		t.Fatal(e)
	}
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	s.password(email, "email")
	if e := store.ResetSecondStep(ctx, s.admin, "nobody@example.test"); e != store.ErrAccountNotFound {
		t.Fatal(e)
	}
	if e := store.ResetSecondStep(ctx, testdb.API(t), email); e == nil || e == store.ErrAccountNotFound {
		t.Fatal("the API can reset a second step", e)
	}
}

func TestSecondStepSecretsAreKeptFromTheDatabase(t *testing.T) {
	s := newSite(t, "local")
	ctx := context.Background()
	email := s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	p, backup := s.addPhone(email)
	var found int
	plain := strings.ReplaceAll(backup[0], "-", "")
	if e := s.admin.QueryRow(ctx, `select (select count(*) from cufs.authenticators where position($1::bytea in secret)>0)
 +(select count(*) from cufs.backup_codes where code_hash in ($2,encode(sha256(convert_to($2,'UTF8')),'hex')))`, p.secret, plain).Scan(&found); e != nil || found != 0 {
		t.Fatal(found, e)
	}
	for _, q := range []string{
		"select secret from cufs.authenticators", "select code_hash from cufs.backup_codes", "select id from cufs.challenges",
		"select cufs.put_backup_codes(gen_random_uuid(),'{}')", "select cufs.login_mark(gen_random_uuid())", "select cufs.challenge_mail(gen_random_uuid())",
	} {
		if _, e := testdb.API(t).Exec(ctx, q); testdb.Code(e) != "42501" {
			t.Errorf("%s: %v", q, e)
		}
	}
	for _, q := range []string{"select cufs.try_challenge('x')", "select cufs.session_fresh('x')", "select id from cufs.challenges"} {
		if _, e := testdb.Worker(t).Exec(ctx, q); testdb.Code(e) != "42501" {
			t.Errorf("worker, %s: %v", q, e)
		}
	}
}
