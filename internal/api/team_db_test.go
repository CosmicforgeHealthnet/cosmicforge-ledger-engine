package api_test

import (
	"context"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// shopOf signs an owner in to a new shop and returns the shop's path and the owner's email.
func (s *site) shopOf() (path, email string) {
	s.t.Helper()
	email = s.person()
	shop, e := store.Merchants{Pool: s.admin}.Create(context.Background(), "Ada Stores", email)
	if e != nil {
		s.t.Fatal(e)
	}
	s.want(s.signIn(email, goodPassword), 200, "")
	return "/v1/merchants/" + shop.ID, email
}
func (s *site) add(shop, email, role string) {
	s.t.Helper()
	if e := (store.Merchants{Pool: s.admin}).SetMember(context.Background(), shop[len("/v1/merchants/"):], email, role); e != nil {
		s.t.Fatal(e)
	}
}
func (s *site) inviteTo(shop, email, role string) response {
	return s.send("POST", shop+"/team/invitations", jsonBody("email", email, "role", role))
}

// link does the worker's part: it gives the open invitation of this email a code.
func (s *site) link(email string) string {
	s.t.Helper()
	code := store.NewSecret()
	var ok bool
	if e := s.admin.QueryRow(context.Background(), "select cufs.email_invitation_code((select id from cufs.invitations where email=$1 and closed_at is null),$2)", email, store.Digest(code)).Scan(&ok); e != nil || !ok {
		s.t.Fatal("no link", ok, e)
	}
	return code
}
func (s *site) join(code, password string) response {
	r := s.send("POST", "/v1/auth/join", jsonBody("code", code, "password", password))
	s.keep(r)
	return r
}

// people returns the team as email to role, and the IDs.
func (s *site) people(shop string) (roles, ids map[string]string, invited []any) {
	s.t.Helper()
	r := s.send("GET", shop+"/team", "")
	s.want(r, 200, "")
	roles, ids = map[string]string{}, map[string]string{}
	for _, x := range r.Body["members"].([]any) {
		m := x.(map[string]any)
		roles[m["email"].(string)], ids[m["email"].(string)] = m["role"].(string), m["id"].(string)
	}
	return roles, ids, r.Body["invitations"].([]any)
}

func TestInviteSomebodyNew(t *testing.T) {
	s := newSite(t, "staging")
	shop, owner := s.shopOf()
	email := newEmail()
	s.want(s.inviteTo(shop, email, "boss"), 422, "invalid_role")
	s.want(s.inviteTo(shop, "nobody", "checker"), 422, "invalid_email")
	s.want(s.inviteTo(shop, owner, "checker"), 409, "already_member")
	s.want(s.inviteTo(shop, email, "auditor"), 200, "")
	old := s.link(email)
	s.want(s.inviteTo(shop, email, "checker"), 200, "") // another role replaces the first invitation
	code := s.link(email)
	if _, _, invited := s.people(shop); len(invited) != 1 || invited[0].(map[string]any)["role"] != "checker" || invited[0].(map[string]any)["invited_by"] != owner {
		t.Fatal(invited)
	}

	x := s.other()
	x.want(x.send("POST", "/v1/auth/invitation", jsonBody("code", old)), 422, "invitation_ended")
	x.want(x.join(old, goodPassword), 422, "invitation_ended")
	seen := x.send("POST", "/v1/auth/invitation", jsonBody("code", code))
	x.want(seen, 200, "")
	if seen.Body["shop"] != "Ada Stores" || seen.Body["role"] != "checker" || seen.Body["email"] != email || seen.Body["known"] != false {
		t.Fatal(seen.Body)
	}
	x.want(x.join(code, ""), 422, "weak_password")
	x.want(x.join(code, "password1234"), 422, "weak_password")
	in := x.join(code, goodPassword)
	x.want(in, 200, "")
	if in.Body["signed_in"] != true || in.Body["email"] != email || shop != "/v1/merchants/"+in.Body["merchant_id"].(string) {
		t.Fatal(in.Body)
	}
	x.want(x.join(code, goodPassword), 422, "invitation_ended")
	x.want(x.send("GET", shop+"/intents", ""), 200, "")

	// A second person can now approve what the owner asks for.
	testdb.Fund(t, s.admin, in.Body["merchant_id"].(string), 5000)
	made := s.send("POST", shop+"/intents", body("transfer"), "Idempotency-Key", testdb.Key())
	s.want(made, 201, "")
	path := shop + "/intents/" + made.Body["id"].(string) + "/approve"
	x.want(x.send("POST", path, jsonBody("reason", "checked")), 200, "")
	// An owner does not have to wait for anybody.
	made = s.send("POST", shop+"/intents", body("transfer"), "Idempotency-Key", testdb.Key())
	s.want(made, 201, "")
	s.want(s.send("POST", shop+"/intents/"+made.Body["id"].(string)+"/approve", jsonBody("reason", "mine")), 200, "")

	// Only owners see or change the team.
	x.want(x.send("GET", shop+"/team", ""), 403, "forbidden")
	x.want(x.inviteTo(shop, newEmail(), "owner"), 403, "forbidden")
	// The person's next sign-in is an ordinary one, with a second step.
	s.other().password(email, "email")
}

func TestInviteSomebodyWithAnAccount(t *testing.T) {
	s := newSite(t, "local")
	shop, _ := s.shopOf()
	email := s.person()
	s.want(s.inviteTo(shop, email, "developer"), 200, "")
	x := s.other()
	code := x.link(email)
	if r := x.send("POST", "/v1/auth/invitation", jsonBody("code", code)); r.Body["known"] != true {
		t.Fatal(r.Body)
	}
	// The link puts them in the shop. It opens no session and changes no password.
	in := x.join(code, "another long phrase")
	x.want(in, 200, "")
	if in.Body["signed_in"] != false || in.Header.Get("Set-Cookie") != "" {
		t.Fatal(in)
	}
	x.want(x.signIn(email, "another long phrase"), 401, "wrong_login")
	x.want(x.signIn(email, goodPassword), 200, "")
	x.want(x.send("GET", shop+"/intents", ""), 200, "")

	// An owner cannot switch a disabled account on again.
	if e := store.Disable(context.Background(), s.admin, email); e != nil {
		t.Fatal(e)
	}
	_, ids, _ := s.people(shop)
	s.want(s.send("POST", shop+"/team/members/"+ids[email]+"/remove", "{}"), 200, "")
	s.want(s.inviteTo(shop, email, "developer"), 200, "") // the owner is not told why nothing happens
	x.want(x.join(x.link(email), goodPassword), 422, "invitation_ended")

	// Somebody with an account but no password yet chooses one here.
	fresh := newEmail()
	s.invite(fresh)
	s.want(s.inviteTo(shop, fresh, "auditor"), 200, "")
	y := s.other()
	in = y.join(y.link(fresh), goodPassword)
	y.want(in, 200, "")
	if in.Body["signed_in"] != true {
		t.Fatal(in.Body)
	}
	y.want(y.send("GET", shop+"/intents", ""), 200, "")
}

func TestInvitationsEnd(t *testing.T) {
	s := newSite(t, "local")
	shop, owner := s.shopOf()
	email := newEmail()
	s.want(s.inviteTo(shop, email, "maker"), 200, "")
	code := s.link(email)
	_, _, invited := s.people(shop)
	cancel := shop + "/team/invitations/" + invited[0].(map[string]any)["id"].(string) + "/cancel"
	stranger := s.other()
	theirs, _ := stranger.shopOf()
	stranger.want(stranger.send("POST", theirs+cancel[len(shop):], "{}"), 404, "not_found") // another shop's
	s.want(s.send("POST", cancel, "{}"), 200, "")
	s.want(s.send("POST", cancel, "{}"), 404, "not_found")
	x := s.other()
	x.want(x.join(code, goodPassword), 422, "invitation_ended")

	s.want(s.inviteTo(shop, email, "maker"), 200, "")
	code = s.link(email)
	s.exec("update cufs.invitations set expires_at=now() where email=$1", email)
	x.want(x.join(code, goodPassword), 422, "invitation_ended")
	if _, _, invited = s.people(shop); invited[0].(map[string]any)["expired"] != true {
		t.Fatal(invited)
	}

	// Whoever sent it must still be an owner: a thrown-out owner leaves no way back in.
	second := s.person()
	s.add(shop, second, "owner")
	bad := s.other()
	bad.want(bad.signIn(second, goodPassword), 200, "")
	back := newEmail()
	bad.want(bad.inviteTo(shop, back, "owner"), 200, "")
	code = s.link(back)
	_, ids, _ := s.people(shop)
	s.want(s.send("POST", shop+"/team/members/"+ids[second]+"/role", jsonBody("role", "auditor")), 200, "")
	x.want(x.send("POST", "/v1/auth/invitation", jsonBody("code", code)), 422, "invitation_ended")
	x.want(x.join(code, goodPassword), 422, "invitation_ended")
	if roles, _, invited := s.people(shop); len(invited) != 1 || roles[second] != "auditor" || roles[owner] != "owner" {
		t.Fatal(roles, invited)
	}

	// Two people opening one link at the same moment: one wins.
	s.want(s.inviteTo(shop, newEmail(), "maker"), 200, "")
	last := newEmail()
	s.want(s.inviteTo(shop, last, "maker"), 200, "")
	code = s.link(last)
	var wg sync.WaitGroup
	got := make([]int, 4)
	for i := range got {
		y := s.other()
		wg.Go(func() { got[i] = y.join(code, goodPassword).Code })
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
	if won != 1 {
		t.Fatal(got)
	}
}

func TestChangingTheTeam(t *testing.T) {
	s := newSite(t, "local")
	shop, owner := s.shopOf()
	email := s.person()
	s.add(shop, email, "maker")
	x := s.other()
	x.want(x.signIn(email, goodPassword), 200, "")
	_, ids, _ := s.people(shop)
	them, me := shop+"/team/members/"+ids[email], shop+"/team/members/"+ids[owner]

	s.want(s.send("POST", them+"/role", jsonBody("role", "boss")), 422, "invalid_role")
	s.want(s.send("POST", me+"/role", jsonBody("role", "auditor")), 409, "last_owner")
	s.want(s.send("POST", me+"/remove", "{}"), 409, "last_owner")
	x.want(x.send("POST", them+"/role", jsonBody("role", "owner")), 403, "forbidden") // nobody promotes themselves
	s.want(s.send("POST", shop+"/team/members/"+testdb.NewTenant(t, s.admin).ID+"/remove", "{}"), 404, "not_found")

	// A change works at once, also for somebody who is signed in.
	x.want(x.send("POST", shop+"/intents", body("payment"), "Idempotency-Key", testdb.Key()), 201, "")
	s.want(s.send("POST", them+"/role", jsonBody("role", "auditor")), 200, "")
	x.want(x.send("POST", shop+"/intents", body("payment"), "Idempotency-Key", testdb.Key()), 403, "forbidden")
	s.want(s.send("POST", them+"/role", jsonBody("role", "auditor")), 200, "") // no change, no news
	s.want(s.send("POST", them+"/remove", "{}"), 200, "")
	x.want(x.send("GET", shop+"/intents", ""), 401, "unauthenticated")
	x.want(x.send("GET", "/v1/auth/session", ""), 200, "") // their own account stays
	s.want(s.send("POST", them+"/remove", "{}"), 404, "not_found")
	var events int
	if e := s.admin.QueryRow(context.Background(), "select count(*) from cufs.team_events where account_id=$1", ids[email]).Scan(&events); e != nil || events != 2 {
		t.Fatal(events, e)
	}

	// Everything needs a recent code, so a stolen session cannot add an accomplice.
	s.stale()
	for path, in := range map[string]string{"/team/invitations": jsonBody("email", newEmail(), "role", "owner"), "/team/members/" + ids[owner] + "/role": jsonBody("role", "maker"),
		"/team/members/" + ids[owner] + "/remove": "{}", "/team/invitations/" + ids[owner] + "/cancel": "{}"} {
		s.want(s.send("POST", shop+path, in), 403, "second_step_required")
		s.want(s.send("POST", shop+path, in, "Origin", ""), 403, "origin_required")
	}
	s.want(s.send("GET", shop+"/team", ""), 200, "") // looking does not
	s.want(s.other().send("GET", shop+"/team", ""), 401, "unauthenticated")
	stranger := s.other()
	stranger.shopOf()
	stranger.want(stranger.send("GET", shop+"/team", ""), 401, "unauthenticated")
}

// Two owners who remove each other at the same moment must not leave the shop without one.
func TestAShopAlwaysKeepsAnOwner(t *testing.T) {
	s := newSite(t, "local")
	for range 5 {
		a := s.other()
		shop, one := a.shopOf()
		two := s.person()
		s.add(shop, two, "owner")
		b := s.other()
		b.want(b.signIn(two, goodPassword), 200, "")
		_, ids, _ := a.people(shop)
		var wg sync.WaitGroup
		var got [2]int
		wg.Go(func() { got[0] = a.send("POST", shop+"/team/members/"+ids[two]+"/remove", "{}").Code })
		wg.Go(func() { got[1] = b.send("POST", shop+"/team/members/"+ids[one]+"/remove", "{}").Code })
		wg.Wait()
		if (got[0] == 200) == (got[1] == 200) {
			t.Fatal(got)
		}
	}
	// An owner whose account is disabled does not count as one.
	shop, owner := s.shopOf()
	other := s.person()
	s.add(shop, other, "owner")
	if e := store.Disable(context.Background(), s.admin, other); e != nil {
		t.Fatal(e)
	}
	_, ids, _ := s.people(shop)
	s.want(s.send("POST", shop+"/team/members/"+ids[owner]+"/remove", "{}"), 409, "last_owner")
}

func TestInvitationsAreLimited(t *testing.T) {
	s := newSite(t, "local")
	email := newEmail()
	for range 5 {
		x := s.other()
		shop, _ := x.shopOf()
		x.want(x.inviteTo(shop, email, "maker"), 200, "")
	}
	x := s.other()
	shop, _ := x.shopOf()
	x.want(x.inviteTo(shop, email, "maker"), 429, "too_many_attempts") // many shops, one victim
	for range 29 {
		x.want(x.inviteTo(shop, newEmail(), "maker"), 200, "")
	}
	x.want(x.inviteTo(shop, newEmail(), "maker"), 429, "too_many_attempts")
}

// The database refuses as well, should the API's own account be taken over.
func TestTheDatabaseProtectsTheTeam(t *testing.T) {
	s := newSite(t, "local")
	ctx, api := context.Background(), testdb.API(t)
	shop, owner := s.shopOf()
	id := shop[len("/v1/merchants/"):]
	_, ids, _ := s.people(shop)
	session := testdb.Hash(s.cookie.Value)
	s.stale()
	for _, hash := range []string{session, testdb.Hash("made up")} {
		var invited, changed string
		if e := api.QueryRow(ctx, "select (select status from cufs.invite_member($1,$2,'x@example.test','owner')),(select status from cufs.change_member($1,$2,$3,'maker'))", hash, id, ids[owner]).Scan(&invited, &changed); e != nil || invited != "refused" || changed != "refused" {
			t.Fatal(invited, changed, e)
		}
	}
	for _, q := range []string{"select 1 from cufs.invitations", "select 1 from cufs.team_events", "update cufs.memberships set role='owner'",
		"select cufs.email_invitation_code(gen_random_uuid(),'x')", "select cufs.is_owner(gen_random_uuid(),gen_random_uuid())", "select cufs.team_audit(gen_random_uuid(),gen_random_uuid(),'x')"} {
		if _, e := api.Exec(ctx, q); testdb.Code(e) != "42501" {
			t.Errorf("%s: %v", q, e)
		}
	}
	if _, e := testdb.Worker(t).Exec(ctx, "select cufs.invite_member('x',gen_random_uuid(),'x@example.test','owner')"); testdb.Code(e) != "42501" {
		t.Error("the worker can invite", e)
	}
}
