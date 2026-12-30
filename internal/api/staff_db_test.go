package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/api"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// worker is somebody of CosmicForge in their own browser.
type worker struct {
	*site
	id, email, name string
	phone           phone
}

// hired adds somebody with the operator command. They choose a password and sign in with an emailed code only.
func (s *site) hired(role string) worker {
	s.t.Helper()
	w := worker{site: s.other(), email: newEmail(), name: "Staff " + testdb.Key()[:12]}
	in, e := store.Merchants{Pool: s.admin}.PutStaff(context.Background(), store.NewStaff{Email: w.email, Name: w.name, Role: role, Reason: "Test"})
	if e != nil || in.Code == "" {
		s.t.Fatal(in, e)
	}
	if e = s.admin.QueryRow(context.Background(), "select id::text from cufs.accounts where email=$1", w.email).Scan(&w.id); e != nil {
		s.t.Fatal(e)
	}
	w.want(w.choose(in.Code, goodPassword), 200, "")
	w.want(w.signIn(w.email, goodPassword), 200, "")
	return w
}

// staffMember is somebody of CosmicForge who may start working.
func (s *site) staffMember(role string) worker {
	s.t.Helper()
	w := s.hired(role)
	w.phone, _ = w.addPhone(w.email)
	return w
}
func (w worker) ask(path string) response { return w.send("GET", "/v1/staff/"+path, "") }
func (w worker) act(path string, pairs ...string) response {
	return w.send("POST", "/v1/staff/"+path, jsonBody(pairs...))
}

// heldPayout is a payout above the amount that a person has to look at.
func (c client) heldPayout() string {
	c.t.Helper()
	admin, over := testdb.Migrator(c.t), int64(1000)
	testdb.Fund(c.t, admin, c.ID, 100_000)
	if e := (store.Merchants{Pool: admin}).SetRiskRule(c.t.Context(), c.ID, financial.RiskRule{Kind: "transfer", ReviewOver: &over}, "Test"); e != nil {
		c.t.Fatal(e)
	}
	made := c.do("maker", "POST", "/payouts", payoutBody(c.recipient(), 5000))
	c.want(made, 201, "")
	id := made.Body["id"].(string)
	c.want(c.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 200, "")
	c.look(id, true)
	return id
}

// look is the worker looking at a payout: it holds it, or sends it.
func (c client) look(id string, held bool) {
	c.t.Helper()
	if x, e := testdb.Executions(c.t).Begin(c.t.Context(), c.ID, id, time.Minute); e != nil || (x.Wait > 0) != held {
		c.t.Fatal(x, e)
	}
}

// waiting finds a case in the list of a person, or nil.
func (w worker) waiting(id string) map[string]any {
	w.t.Helper()
	for offset := 0; ; offset += 100 {
		r := w.ask(fmt.Sprintf("cases?limit=100&offset=%d", offset))
		w.want(r, 200, "")
		items := r.Body["items"].([]any)
		for _, x := range items {
			if m := x.(map[string]any); m["request_id"] == id {
				return m
			}
		}
		if len(items) < 100 {
			return nil
		}
	}
}

func TestStaffNeedAnAuthenticatorAppAndItsCode(t *testing.T) {
	s := newSite(t, "staging")
	w := s.hired("compliance")
	me := w.ask("me")
	w.want(me, 200, "")
	if me.Body["needs"] != "authenticator" || me.Body["role"] != "compliance" {
		t.Fatal(me.Body)
	}
	// The emailed code opened the session, and that is not enough.
	w.want(w.ask("cases"), 403, "authenticator_required")
	w.phone, _ = w.addPhone(w.email)
	w.want(w.ask("cases"), 200, "")
	if me = w.ask("me"); me.Body["needs"] != "" {
		t.Fatal(me.Body)
	}
	// Reading goes on in an older session; deciding does not.
	w.stale()
	w.exec("update cufs.authenticators set confirmed_at=now()-interval '1 day' where account_id=$1", w.id)
	w.want(w.ask("cases"), 200, "")
	none := "cases/" + newID() + "/" + newID()
	w.want(w.act(none+"/stop", "note", "x"), 403, "second_step_required")
	// A browser that is trusted for 30 days skips the code, and then opens nothing here.
	w.exec("update cufs.sessions set verified_at=null where token_hash=$1", testdb.Hash(w.cookie.Value))
	w.want(w.ask("cases"), 403, "second_step_required")
	if me = w.ask("me"); me.Body["needs"] != "second_step" {
		t.Fatal(me.Body)
	}
	w.want(s.other().send("GET", "/v1/staff/cases", ""), 401, "unauthenticated")
}

func TestStaffAndShopsStayApart(t *testing.T) {
	s := newSite(t, "staging")
	shop, owner := s.shopOf()
	// The highest role in a shop is nothing here.
	for _, path := range []string{"me", "cases", "people", "log", "emergency-access"} {
		s.want(s.send("GET", "/v1/staff/"+path, ""), 403, "forbidden")
	}
	// Somebody of a shop cannot become staff, and staff cannot join a shop, whichever way is tried.
	m := store.Merchants{Pool: s.admin}
	if _, e := m.PutStaff(t.Context(), store.NewStaff{Email: owner, Name: "Ada", Role: "support", Reason: "x"}); e != store.ErrUsedOutside {
		t.Fatal(e)
	}
	admin, w := s.staffMember("security_admin"), s.staffMember("compliance")
	admin.want(admin.act("people", "email", owner, "name", "Ada", "role", "support", "reason", "x"), 409, "account_used_elsewhere")
	if e := m.SetMember(t.Context(), shop[len("/v1/merchants/"):], w.email, "viewer"); e == nil {
		t.Fatal("staff became a member")
	}
	s.want(s.inviteTo(shop, w.email, "auditor"), 200, "")
	s.want(s.other().join(s.link(w.email), ""), 409, "account_used_elsewhere")
	w.want(w.send("GET", shop+"/intents", ""), 401, "unauthenticated") // as for anybody who is not in this shop
	w.want(w.ask("cases"), 200, "")
	// Nor do they use a staff account in another app.
	app := s.connect("sign_in")
	var n int
	if e := s.admin.QueryRow(t.Context(), "select count(*) from cufs.sign_in_app($1,$2,(select redirect_uris[1] from cufs.connected_apps where code=$2))", testdb.Hash(w.cookie.Value), app.code).Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	if e := s.admin.QueryRow(t.Context(), "select count(*) from cufs.sign_in_app($1,$2,(select redirect_uris[1] from cufs.connected_apps where code=$2))", testdb.Hash(s.cookie.Value), app.code).Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
}

func TestLettingGoNeedsTwoPeople(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	id := c.heldPayout()
	one, two, support := s.staffMember("compliance"), s.staffMember("compliance"), s.staffMember("support")
	path := "cases/" + c.ID + "/" + id
	got := one.waiting(id)
	if got == nil || got["amount_minor"] != "5000" || got["state"] != "in_review" || got["owner"] != nil || got["priority"] != "normal" || got["why"] != "Large amount" {
		t.Fatal(got)
	}
	// Support works on the case, sees less of it and decides nothing.
	less := support.waiting(id)
	if name, _ := less["recipient"].(string); less == nil || !strings.Contains(name, "***") || name == got["recipient"] || less["reason"] != "" {
		t.Fatal(less, got)
	}
	support.want(support.act(path+"/take"), 200, "")
	support.want(support.act(path+"/note", "note", "Called the shop"), 200, "")
	support.want(support.act(path+"/note"), 422, "invalid_request")
	support.want(support.act(path+"/priority", "note", "urgent"), 422, "invalid_request")
	support.want(support.act(path+"/priority", "note", "high"), 200, "")
	for _, a := range []string{"recommend", "return", "allow", "stop"} {
		support.want(support.act(path+"/"+a, "note", "x"), 403, "forbidden")
	}
	one.want(one.act(path+"/explode", "note", "x"), 422, "invalid_request")
	one.want(one.act(path+"/allow", "note", "x"), 409, "not_recommended")
	one.want(one.act(path+"/return", "note", "x"), 409, "conflict")
	one.want(one.act(path+"/recommend"), 422, "invalid_request")
	one.want(one.act(path+"/recommend", "note", "The invoice fits"), 200, "")
	one.want(one.act(path+"/recommend", "note", "Again"), 409, "conflict")
	one.want(one.act(path+"/allow", "note", "Myself"), 409, "somebody_else_must")
	c.look(id, true)
	// The second person may disagree, and then it starts again.
	two.want(two.act(path+"/return", "note", "Ask for the invoice"), 200, "")
	two.want(two.act(path+"/allow", "note", "x"), 409, "not_recommended")
	one.want(one.act(path+"/recommend", "note", "Here it is"), 200, "")
	two.stale()
	two.want(two.act(path+"/allow", "note", "Agreed"), 403, "second_step_required")
	two.exec("update cufs.sessions set verified_at=now() where token_hash=$1", testdb.Hash(two.cookie.Value))
	two.want(two.act(path+"/allow", "note", "Agreed"), 200, "")
	one.want(one.act(path+"/stop", "note", "Too late"), 409, "conflict")
	if one.waiting(id) != nil {
		t.Fatal("a decided case still waits")
	}
	r := one.ask(path)
	one.want(r, 200, "")
	done := r.Body["case"].(map[string]any)
	if done["state"] != "allowed" || done["decided_by"] != two.name || done["decision_reason"] != "Agreed" || done["owner"] != support.name {
		t.Fatal(done)
	}
	steps := []string{}
	for _, x := range r.Body["history"].([]any) {
		steps = append(steps, x.(map[string]any)["action"].(string))
	}
	if strings.Join(steps, " ") != "case.taken case.note case.priority case.recommended case.returned case.recommended case.allowed" {
		t.Fatal(steps)
	}
	if n, e := c.scoped("select 1 from cufs.audit_events where aggregate_id=$1 and action='risk.allowed'", id); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	c.look(id, false)
	// The auditor finds who looked at the case, and changes nothing.
	auditor := s.staffMember("auditor")
	log := auditor.ask("log?about=" + id + "&staff=" + one.id)
	auditor.want(log, 200, "")
	seen := false
	for _, x := range log.Body["items"].([]any) {
		seen = seen || x.(map[string]any)["action"] == "case.viewed"
	}
	if !seen {
		t.Fatal(log.Body)
	}
}

func TestOnePersonStops(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	id := c.heldPayout()
	w := s.staffMember("compliance")
	path := "cases/" + c.ID + "/" + id
	// Another shop's name does not open this case.
	w.want(w.act("cases/"+newID()+"/"+id+"/stop", "note", "x"), 404, "not_found")
	w.want(w.ask("cases/"+setup(t).ID+"/"+id), 404, "not_found")
	w.want(w.ask("cases/x/"+id), 404, "not_found")
	w.want(w.act(path+"/stop"), 422, "invalid_request")
	w.want(w.act(path+"/stop", "note", "The shop did not ask for it"), 200, "")
	if _, e := testdb.Executions(t).Begin(t.Context(), c.ID, id, time.Minute); e != store.ErrNotFound {
		t.Fatal(e)
	}
	got := c.do("auditor", "GET", "/intents/"+id, "")
	if c.want(got, 200, ""); got.Body["state"] != "failed" {
		t.Fatal(got.Body)
	}
}

// Two people who agree at the same moment decide once.
func TestTwoDecisionsAtOnce(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	id := c.heldPayout()
	one, two, three := s.staffMember("compliance"), s.staffMember("compliance"), s.staffMember("compliance")
	path := "cases/" + c.ID + "/" + id
	one.want(one.act(path+"/recommend", "note", "Fine"), 200, "")
	codes := make(chan int, 2)
	go func() { codes <- two.act(path+"/allow", "note", "Yes").Code }()
	go func() { codes <- three.act(path+"/stop", "note", "No").Code }()
	if a, b := <-codes, <-codes; a+b != 200+409 {
		t.Fatal(a, b)
	}
}

func TestWhoMayDoWhatAsStaff(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	id := c.heldPayout()
	all := map[string]worker{}
	for _, role := range store.StaffRoles {
		all[role] = s.staffMember(role)
	}
	cases := "compliance treasury_maker treasury_checker support auditor"
	for path, may := range map[string]string{"cases": cases, "cases/" + c.ID + "/" + id: cases, "people": "security_admin auditor", "log": "security_admin auditor", "emergency-access": "security_admin auditor"} {
		for role, w := range all {
			if strings.Contains(" "+may+" ", " "+role+" ") {
				w.want(w.ask(path), 200, "")
			} else {
				w.want(w.ask(path), 403, "forbidden")
			}
		}
	}
	for role, w := range all {
		if role != "security_admin" {
			w.want(w.act("people", "email", newEmail(), "name", "X", "role", "support", "reason", "x"), 403, "forbidden")
			w.want(w.act("people/"+all["support"].id+"/stop", "reason", "x"), 403, "forbidden")
			w.want(w.lend(all["support"].id, "auditor", 30), 403, "forbidden")
		}
		if role != "compliance" {
			for _, a := range []string{"recommend", "allow", "stop", "return"} {
				w.want(w.act("cases/"+c.ID+"/"+id+"/"+a, "note", "x"), 403, "forbidden")
			}
		}
	}
}

func (w worker) lend(to, role string, minutes int) response {
	b, _ := json.Marshal(map[string]any{"staff_id": to, "role": role, "minutes": minutes, "reason": "Nobody else is there"})
	return w.send("POST", "/v1/staff/emergency-access", string(b))
}

func TestASecurityAdminLooksAfterStaff(t *testing.T) {
	s := newSite(t, "staging")
	admin := s.staffMember("security_admin")
	email := newEmail()
	admin.want(admin.act("people", "email", email, "name", "Bola", "role", "owner", "reason", "x"), 422, "invalid_request")
	admin.want(admin.act("people", "email", email, "name", "Bola", "role", "support"), 422, "invalid_request")
	r := admin.act("people", "email", strings.ToUpper(email), "name", "Bola", "role", "support", "reason", "New colleague")
	admin.want(r, 200, "")
	if s.events(email, "password_requested") != 1 {
		t.Fatal("no email to choose a password")
	}
	admin.want(admin.act("people", "email", admin.email, "name", "Me", "role", "compliance", "reason", "x"), 409, "somebody_else_must")
	admin.want(admin.act("people/"+admin.id+"/stop", "reason", "x"), 409, "somebody_else_must")
	// A new role counts at once, and stopping ends everything at once.
	w := s.staffMember("support")
	w.want(w.ask("people"), 403, "forbidden")
	admin.want(admin.act("people", "email", w.email, "name", w.name, "role", "auditor", "reason", "Moves"), 200, "")
	w.want(w.ask("people"), 200, "")
	admin.want(admin.act("people/"+w.id+"/stop", "reason", "Leaves"), 200, "")
	w.want(w.ask("people"), 401, "unauthenticated")
	admin.want(admin.act("people/"+w.id+"/stop", "reason", "Leaves"), 404, "not_found")
	if x := s.other().signIn(w.email, goodPassword); x.Code == 200 {
		t.Fatal("somebody who left signed in")
	}
	log := admin.ask("log?about=" + w.id)
	admin.want(log, 200, "")
	if log.Body["total"].(float64) != 3 || log.Body["items"].([]any)[2].(map[string]any)["who"] != "Operator command" {
		t.Fatal(log.Body)
	}
	admin.want(admin.ask("log?about=x"), 400, "invalid_filter")
	admin.stale()
	admin.want(admin.act("people", "email", newEmail(), "name", "X", "role", "support", "reason", "x"), 403, "second_step_required")
}

func TestEmergencyAccessEndsAndIsReviewed(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	id := c.heldPayout()
	admin, other, w := s.staffMember("security_admin"), s.staffMember("security_admin"), s.staffMember("support")
	stop := "cases/" + c.ID + "/" + id + "/recommend"
	for _, x := range []struct {
		to, role string
		minutes  int
		code     int
		problem  string
	}{
		{w.id, "treasury_checker", 60, 422, "invalid_request"}, {w.id, "security_admin", 60, 422, "invalid_request"}, {w.id, "compliance", 241, 422, "invalid_request"},
		{w.id, "compliance", 14, 422, "invalid_request"}, {admin.id, "compliance", 60, 409, "somebody_else_must"}, {other.id, "compliance", 60, 403, "forbidden"},
		{newID(), "compliance", 60, 404, "not_found"}, {w.id, "support", 60, 409, "conflict"},
	} {
		admin.want(admin.lend(x.to, x.role, x.minutes), x.code, x.problem)
	}
	w.want(w.act(stop, "note", "x"), 403, "forbidden")
	given := admin.lend(w.id, "compliance", 60)
	admin.want(given, 201, "")
	path := "emergency-access/" + given.Body["id"].(string)
	w.want(w.act(stop, "note", "Fine"), 200, "")
	other.want(other.act(path+"/review", "reason", "Looks right"), 409, "conflict") // it still runs
	s.staffMember("auditor").want(s.staffMember("auditor").act(path+"/end"), 404, "not_found")
	w.want(w.act(path+"/end"), 200, "")
	w.want(w.act(path+"/end"), 404, "not_found")
	w.want(w.act(stop, "note", "x"), 403, "forbidden")
	admin.want(admin.act(path+"/review", "reason", "Mine"), 409, "somebody_else_must")
	other.want(other.act(path+"/review"), 422, "invalid_request")
	other.want(other.act(path+"/review", "reason", "Looks right"), 200, "")
	other.want(other.act(path+"/review", "reason", "Again"), 409, "conflict")
	// Time alone ends it too, and so does a new role.
	admin.want(admin.lend(w.id, "auditor", 15), 201, "")
	w.want(w.ask("people"), 200, "")
	admin.exec("update cufs.staff_emergencies set given_at=now()-interval '1 hour',ends_at=now()-interval '1 minute' where staff_id=$1 and role='auditor'", w.id)
	w.want(w.ask("people"), 403, "forbidden")
	admin.want(admin.lend(w.id, "compliance", 60), 201, "")
	admin.want(admin.act("people", "email", w.email, "name", w.name, "role", "security_admin", "reason", "Moves"), 200, "")
	w.want(w.act(stop, "note", "x"), 403, "forbidden")
}

// With an address of its own, the staff area is closed to every other page, and that address opens nothing of a shop.
func TestStaffWorkOnTheirOwnAddress(t *testing.T) {
	const staff = "https://staff.example.test"
	s := newSite(t, "staging", func(x *api.Service) { x.StaffOrigin = staff })
	w := s.staffMember("auditor")
	w.want(w.ask("me"), 403, "origin_not_allowed")
	w.want(w.send("GET", "/v1/staff/me", "", "Origin", ""), 403, "origin_not_allowed")
	r := w.send("GET", "/v1/staff/me", "", "Origin", staff)
	w.want(r, 200, "")
	if r.Header.Get("Access-Control-Allow-Origin") != staff || r.Header.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal(r.Header)
	}
	w.want(w.send("GET", "/v1/auth/session", "", "Origin", staff), 200, "")
	if got := w.send("GET", "/v1/merchants/"+newID()+"/intents", "", "Origin", staff); got.Code != http.StatusForbidden || got.Body["code"] != "origin_not_allowed" {
		t.Fatal(got)
	}
}
