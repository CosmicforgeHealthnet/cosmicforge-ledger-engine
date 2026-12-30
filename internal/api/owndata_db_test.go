package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// one reads a single value as the operator.
func (s *site) one(q string, args ...any) (out string) {
	s.t.Helper()
	if e := s.admin.QueryRow(context.Background(), q, args...).Scan(&out); e != nil {
		s.t.Fatal(e, q)
	}
	return
}
func (s *site) accountID(email string) string {
	s.t.Helper()
	return s.one("select id::text from cufs.accounts where email=$1", email)
}

// newShop makes a shop for somebody who may be signed in already.
func (s *site) newShop(name, email string) string {
	s.t.Helper()
	shop, e := store.Merchants{Pool: s.admin}.Create(context.Background(), name, email)
	if e != nil {
		s.t.Fatal(e)
	}
	return shop.ID
}
func (s *site) joins(shop, email, role string) {
	s.t.Helper()
	if e := (store.Merchants{Pool: s.admin}).SetMember(context.Background(), shop, email, role); e != nil {
		s.t.Fatal(e)
	}
}

// changeCode asks for a new address and puts a code in the email, as the worker does.
func (s *site) changeCode(to string) string {
	s.t.Helper()
	s.want(s.send("POST", "/v1/me/email", jsonBody("email", to)), 200, "")
	code := store.NewSecret()
	s.one("select cufs.email_change_code((select id from cufs.account_mails where email=$1 order by created_at desc limit 1),$2)::text", to, store.Digest(code))
	return code
}
func (s *site) useCode(code string) response {
	return s.send("POST", "/v1/me/email/confirm", jsonBody("code", code))
}

func TestAPersonGetsTheirData(t *testing.T) {
	s := newSite(t, "staging")
	a := s.connect("people", "sign_in", "read")
	email, other := s.user(), s.person()
	shop := s.newShop("Ada Market", email)
	s.joins(shop, other, "maker")
	a.signsIn("", s)
	s.want(s.other().send("POST", "/v1/me/data", "{}"), 401, "unauthenticated")

	r := s.send("POST", "/v1/me/data", "{}")
	s.want(r, 200, "")
	got := text(r.Body)
	for _, part := range []string{email, "Ada Market", `"role":"owner"`, a.code, `"shares":["openid","email"]`, `"action":"signed_in"`, `"second_step":"email"`} {
		if !strings.Contains(got, part) {
			t.Error("missing:", part, got)
		}
	}
	id := s.accountID(email)
	for name, secret := range map[string]string{"somebody else": other, "a password": "argon2", "the session": testdb.Hash(s.cookie.Value), "the device": testdb.Hash(s.device.Value)} {
		if strings.Contains(got, secret) {
			t.Error("shows", name)
		}
	}
	if n := s.events(email, "data_given"); n != 1 {
		t.Fatal(n)
	}
	if n := s.one("select count(*)::text from river_job where kind='account_event_v1' and args->>'id'=(select id::text from cufs.account_events where account_id=$1 and action='data_given')", id); n != "1" {
		t.Fatal("the person is not told:", n)
	}
	s.stale()
	s.want(s.send("POST", "/v1/me/data", "{}"), 403, "second_step_required")
}

func TestThePersonChangesTheirEmail(t *testing.T) {
	s := newSite(t, "staging")
	old, taken := s.user(), s.person()
	id := s.accountID(old)
	elsewhere := s.other()
	s.want(elsewhere.signIn(old, goodPassword), 200, "")
	stranger := s.other()
	stranger.user()

	s.want(s.send("POST", "/v1/me/email", `{"email":"no"}`), 422, "invalid_email")
	s.want(s.send("POST", "/v1/me/email", jsonBody("email", strings.ToUpper(old))), 422, "invalid_request")
	// The answer does not show that an address has an account.
	free := newEmail()
	first := s.send("POST", "/v1/me/email", jsonBody("email", taken))
	if second := s.send("POST", "/v1/me/email", jsonBody("email", free)); text(first.Body) != text(second.Body) || first.Code != second.Code {
		t.Fatal(first, second)
	}
	if kind := s.one("select kind from cufs.account_mails where account_id=$1 and email=$2", id, taken); kind != "email_in_use" {
		t.Fatal(kind)
	}
	if got := s.one("select cufs.email_change_code(id,repeat('a',64))::text from cufs.account_mails where account_id=$1 and email=$2", id, taken); got != "false" {
		t.Fatal("a code for an address that somebody has")
	}

	replaced := s.changeCode(newEmail())
	to := newEmail()
	code := s.changeCode(to)
	s.want(s.useCode(replaced), 422, "code_invalid")
	s.want(s.useCode(store.NewSecret()), 422, "code_invalid")
	s.want(stranger.useCode(code), 422, "code_invalid") // the link alone, in somebody else's session
	s.want(s.other().useCode(code), 401, "unauthenticated")
	if s.one("select email from cufs.accounts where id=$1", id) != old {
		t.Fatal("changed too early")
	}
	r := s.useCode(code)
	s.want(r, 200, "")
	if r.Body["email"] != to || s.one("select email from cufs.accounts where id=$1", id) != to {
		t.Fatal(r.Body)
	}
	s.want(s.useCode(code), 422, "code_invalid")
	s.want(s.send("GET", "/v1/auth/session", ""), 200, "")
	s.want(elsewhere.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	s.want(s.other().signIn(old, goodPassword), 401, "wrong_login")
	s.want(s.other().signIn(to, goodPassword), 200, "")
	if told := s.one("select email from cufs.account_mails where account_id=$1 and kind='email_changed'", id); told != old {
		t.Fatal(told)
	}

	// Somebody else: an old link, and an address that got an account meanwhile.
	s = newSite(t, "staging")
	id = s.accountID(s.user())
	late := s.changeCode(newEmail())
	s.exec("update cufs.account_mails set created_at=now()-interval '61 minutes' where account_id=$1 and kind='confirm_email'", id)
	s.want(s.useCode(late), 422, "code_invalid")
	wanted := newEmail()
	race := s.changeCode(wanted)
	s.want(s.other().choose(s.invite(wanted), goodPassword), 200, "")
	s.want(s.useCode(race), 422, "code_invalid")
	s.stale()
	s.want(s.send("POST", "/v1/me/email", jsonBody("email", newEmail())), 403, "second_step_required")
}

func TestAPersonClosesTheirAccount(t *testing.T) {
	s := newSite(t, "staging")
	a := s.connect("people", "sign_in", "read")
	email, other := s.user(), s.person()
	id := s.accountID(email)
	shop := s.newShop("Ada Market", email)
	a.signsIn("", s)
	s.notice(email, "Hello")
	s.exec("insert into cufs.invitations(tenant_id,email,role,invited_by) values($1,$2,'maker',$3)", a.shop.ID, email, s.accountID(other))
	s.want(s.other().send("POST", "/v1/auth/sign-up", jsonBody("business_name", "X", "email", email, "password", goodPassword)), 200, "")
	closing := func(email string) response { return s.send("POST", "/v1/me/close", jsonBody("email", email)) }

	s.want(closing(other), 422, "invalid_request")
	s.want(closing(email), 409, "last_owner")
	s.joins(shop, other, "owner")
	s.stale()
	s.want(closing(email), 403, "second_step_required")
	s.stepUp()
	r := closing(email)
	s.want(r, 200, "")
	for _, c := range (&http.Response{Header: r.Header}).Cookies() {
		if c.MaxAge >= 0 {
			t.Error("a cookie stays:", c)
		}
	}
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	s.want(s.other().signIn(email, goodPassword), 401, "wrong_login")

	// The address is nowhere but in the last email and in the record of who it was.
	rows, e := s.admin.Query(t.Context(), `select c.table_name::text,c.column_name::text from information_schema.columns c join information_schema.tables b using(table_schema,table_name)
 where c.table_schema='cufs' and b.table_type='BASE TABLE' and c.data_type in ('text','jsonb','ARRAY')`)
	if e != nil {
		t.Fatal(e)
	}
	columns, e := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Table, Column string }])
	if e != nil || len(columns) < 100 {
		t.Fatal(len(columns), e)
	}
	found := []string{}
	for _, c := range columns {
		if s.one(fmt.Sprintf("select exists(select 1 from cufs.%q where %q::text like '%%'||$1||'%%')::text", c.Table, c.Column), email) == "true" {
			found = append(found, c.Table+"."+c.Column)
		}
	}
	if fmt.Sprint(found) != "[account_mails.email closed_accounts.email]" && fmt.Sprint(found) != "[closed_accounts.email account_mails.email]" {
		t.Fatal(found)
	}
	for _, table := range []string{"sessions", "devices", "notifications", "password_codes", "challenges", "authenticators", "backup_codes"} {
		if n := s.one("select count(*)::text from cufs."+table+" where account_id=$1", id); n != "0" {
			t.Error(table, n)
		}
	}
	if got := s.one("select count(*)||' '||count(*) filter (where active) from cufs.memberships where subject=$1", id); got != "1 0" {
		t.Error(got)
	}
	if got := s.one("select shares::text||coalesce(connected_at::text,'') from cufs.app_people l join cufs.people p on p.id=l.person_id where p.account_id=$1", id); got != "{}" {
		t.Error(got)
	}
	if got := s.one("select action||(select count(*) from river_job j where j.kind='team_event_v1' and j.args->>'id'=v.id::text) from cufs.team_events v where account_id=$1 and actor_id=$1", id); got != "removed1" {
		t.Error(got)
	}

	// The same address can start again, as somebody new.
	s.want(s.other().choose(s.invite(email), goodPassword), 200, "")
	if s.accountID(email) == id {
		t.Fatal("the closed account came back")
	}
}

// Two owners who leave at the same moment do not leave a shop without one.
func TestOneOwnerStays(t *testing.T) {
	s := newSite(t, "staging")
	email := s.user()
	shop := s.newShop("Two Owners", email)
	two := s.other()
	second := two.user()
	s.joins(shop, second, "owner")
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i, p := range []struct {
		*site
		email string
	}{{s, email}, {two, second}} {
		wg.Go(func() { codes[i] = p.send("POST", "/v1/me/close", jsonBody("email", p.email)).Code })
	}
	wg.Wait()
	if codes[0]+codes[1] != 200+409 {
		t.Fatal(codes)
	}
}

func TestStaffKeepTheirAccount(t *testing.T) {
	s := newSite(t, "staging")
	w := s.staffMember("compliance")
	w.want(w.send("POST", "/v1/me/close", jsonBody("email", w.email)), 403, "forbidden")
	w.want(w.send("POST", "/v1/me/email", jsonBody("email", newEmail())), 403, "forbidden")
	w.want(w.send("POST", "/v1/me/data", "{}"), 200, "")
}

// day is a date in Lagos, so many days from now.
func day(days int) string {
	return time.Now().UTC().Add(time.Hour).AddDate(0, 0, days).Format(time.DateOnly)
}

func TestProofsAreConfirmedAndWithdrawn(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	ada, obi, auditor, support := s.staffMember("compliance"), s.staffMember("compliance"), s.staffMember("auditor"), s.staffMember("support")
	proof := func(more ...string) []string {
		return append([]string{"kind", "company", "source", "Company register", "source_ref", "RC-1234", "issued_on", day(-30), "ends_on", day(300)}, more...)
	}
	support.want(support.act("proofs", proof("merchant_id", c.ID)...), 403, "forbidden")
	auditor.want(auditor.act("proofs", proof("merchant_id", c.ID)...), 403, "forbidden")
	support.want(support.ask("proofs"), 403, "forbidden")
	for name, body := range map[string][]string{"about nobody": proof(), "about two": proof("merchant_id", c.ID, "email", "a@example.com"), "wrong kind": proof("merchant_id", c.ID, "kind", "face"),
		"no source": proof("merchant_id", c.ID, "source", ""), "a paper": proof("merchant_id", c.ID, "digest", "the whole paper"), "over already": proof("merchant_id", c.ID, "issued_on", day(-60), "ends_on", day(-2)),
		"from tomorrow": proof("merchant_id", c.ID, "issued_on", day(2)), "no end": proof("merchant_id", c.ID, "ends_on", ""), "no such day": proof("merchant_id", c.ID, "ends_on", "2027-02-30")} {
		if r := ada.act("proofs", body...); r.Code != 422 {
			t.Error(name, r.Code, r.Body)
		}
	}
	ada.want(ada.act("proofs", proof("merchant_id", "00000000-0000-4000-8000-000000000000")...), 404, "not_found")
	made := ada.act("proofs", proof("merchant_id", c.ID, "digest", strings.Repeat("a", 64))...)
	ada.want(made, 201, "")
	id := made.Body["id"].(string)

	shop := func(want string) {
		t.Helper()
		r := c.do("owner", "GET", "/proofs", "")
		c.want(r, 200, "")
		if got := text(r.Body); !strings.Contains(got, `"state":"`+want+`"`) || !strings.Contains(got, "Company register") || strings.Contains(got, "RC-1234") || strings.Contains(got, "Forged") || strings.Contains(got, "Staff ") {
			t.Fatal(want, got)
		}
	}
	shop("waiting")
	ada.want(ada.act("proofs/"+id+"/confirm"), 409, "somebody_else_must")
	auditor.want(auditor.act("proofs/"+id+"/confirm"), 403, "forbidden")
	obi.want(obi.act("proofs/"+id+"/confirm"), 200, "")
	obi.want(obi.act("proofs/"+id+"/confirm"), 409, "conflict")
	shop("valid")
	c.want(c.do("maker", "GET", "/proofs", ""), 403, "forbidden")
	if other := setup(t); strings.Contains(text(other.do("owner", "GET", "/proofs", "").Body), "Company") {
		t.Fatal("another shop sees it")
	}
	ada.want(ada.act("proofs/"+id+"/withdraw", "reason", ""), 422, "invalid_request")
	ada.want(ada.act("proofs/"+id+"/withdraw", "reason", "Forged paper"), 200, "")
	ada.want(ada.act("proofs/"+id+"/withdraw", "reason", "Again"), 409, "conflict")
	obi.want(obi.act("proofs/"+id+"/confirm"), 409, "conflict")
	shop("withdrawn")
	list := text(auditor.ask("proofs?state=withdrawn&merchant=" + c.ID).Body)
	for _, part := range []string{id, "Forged paper", ada.name, obi.name, "RC-1234"} {
		if !strings.Contains(list, part) {
			t.Error("missing:", part, list)
		}
	}
	if strings.Contains(text(auditor.ask("proofs?state=valid").Body), id) {
		t.Fatal("a withdrawn proof counts")
	}
	auditor.want(auditor.ask("proofs?state=x"), 422, "invalid_request")
	if log := text(auditor.ask("log?about=" + id).Body); !strings.Contains(log, "proof.recorded") || !strings.Contains(log, "proof.confirmed") || !strings.Contains(log, "proof.withdrawn") {
		t.Fatal(log)
	}

	// A person: by their email, or as an app knows them. They see it themselves, and staff are not among them.
	p := s.other()
	email := p.user()
	face := []string{"kind", "face", "source", "Face check", "source_ref", "F/1", "issued_on", day(0), "ends_on", day(0)}
	ada.want(ada.act("proofs", append(face, "email", newEmail())...), 404, "not_found")
	if r := ada.act("proofs", append(face, "email", obi.email)...); r.Code < 400 {
		t.Fatal("a proof about staff", r.Body)
	}
	made = ada.act("proofs", append(face, "email", email)...)
	ada.want(made, 201, "")
	obi.want(obi.act("proofs/"+made.Body["id"].(string)+"/confirm"), 200, "") // its last day still counts
	a := s.connect("people", "sign_in", "read")
	known := a.as(a.pass("people"), "POST", "/people", `{"subject_ref":"u-1","roles":["doctor"]}`)
	a.want(known, 201, "")
	about := known.Body["id"].(string)
	ada.want(ada.act("proofs", "kind", "licence", "source", "Medical council", "source_ref", "M-9", "issued_on", day(-1), "ends_on", day(90), "app_person_id", about), 201, "")
	if list := text(auditor.ask("proofs").Body); !strings.Contains(list, a.code) && !strings.Contains(list, "HealthNet u-1") {
		t.Fatal(list)
	}
	a.signsIn("", p, "subject_ref", "u-1") // now the two records are one person
	if got := text(p.send("POST", "/v1/me/data", "{}").Body); !strings.Contains(got, "Medical council") || !strings.Contains(got, "Face check") || strings.Contains(got, "M-9") {
		t.Fatal(got)
	}
}
