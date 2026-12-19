package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// notice puts a notification in a person's list.
func (s *site) notice(email, title string) (id string) {
	s.t.Helper()
	if e := s.admin.QueryRow(context.Background(), `insert into cufs.notifications(account_id,event_id,topic,title,body,link,email_state)
 select id,gen_random_uuid(),'security',$2,'B','/forgot-password','off' from cufs.accounts where email=$1 returning id::text`, email, title).Scan(&id); e != nil {
		s.t.Fatal(e)
	}
	return id
}

func TestReadingNotifications(t *testing.T) {
	s := newSite(t, "local")
	const list, read = "/v1/me/notifications", "/v1/me/notifications/read"
	s.want(s.send("GET", list, ""), 401, "unauthenticated")
	s.want(s.send("POST", read, "{}"), 401, "unauthenticated")
	email, other := s.person(), s.person()
	s.want(s.signIn(email, goodPassword), 200, "")
	foreign := s.notice(other, "Not yours")
	expect := func(unread float64, titles ...string) {
		t.Helper()
		r := s.send("GET", list, "")
		s.want(r, 200, "")
		got := []string{}
		for _, x := range r.Body["items"].([]any) {
			m := x.(map[string]any)
			got = append(got, m["title"].(string))
		}
		if r.Body["unread"] != unread || strings.Join(got, ",") != strings.Join(titles, ",") {
			t.Fatal(r.Body)
		}
	}
	expect(0)
	one, two, three := s.notice(email, "1"), s.notice(email, "2"), s.notice(email, "3")
	expect(3, "3", "2", "1")
	s.want(s.send("POST", read, `{"id":"`+one+`"}`), 200, "")
	expect(2, "3", "2", "1")
	s.want(s.send("POST", read, `{"id":"`+two+`","all":true}`), 200, "") // 3 arrived after the person looked
	expect(1, "3", "2", "1")
	for range 2 {
		s.want(s.send("POST", read, `{"id":"`+three+`","all":true}`), 200, "")
	}
	expect(0, "3", "2", "1")
	if r := s.send("GET", list+"?limit=1&offset=1", ""); len(r.Body["items"].([]any)) != 1 || r.Body["items"].([]any)[0].(map[string]any)["title"] != "2" {
		t.Fatal(r.Body)
	}

	s.want(s.send("POST", read, `{"id":"`+foreign+`"}`), 404, "not_found")
	s.want(s.send("POST", read, `{"id":"nope"}`), 404, "not_found")
	s.want(s.send("POST", read, `{"id":"`+one+`"}`, "Origin", ""), 403, "origin_required")
	s.want(s.send("GET", list+"?limit=101", ""), 400, "invalid_pagination")
	var untouched bool
	if e := s.admin.QueryRow(context.Background(), "select read_at is null from cufs.notifications where id=$1", foreign).Scan(&untouched); e != nil || !untouched {
		t.Fatal("someone else's notification was changed", e)
	}
}

// The app looks for news by itself. If that counted as activity, an unattended computer would stay signed in.
func TestLookingForNewsDoesNotKeepTheSessionOpen(t *testing.T) {
	s := newSite(t, "local")
	s.want(s.signIn(s.person(), goodPassword), 200, "")
	seen := func(change string) (idle bool) {
		t.Helper()
		if change != "" {
			if _, e := s.admin.Exec(context.Background(), "update cufs.sessions set seen_at="+change+" where token_hash=$1", testdb.Hash(s.cookie.Value)); e != nil {
				t.Fatal(e)
			}
		}
		if e := s.admin.QueryRow(context.Background(), "select seen_at<now()-interval '5 minutes' from cufs.sessions where token_hash=$1", testdb.Hash(s.cookie.Value)).Scan(&idle); e != nil {
			t.Fatal(e)
		}
		return idle
	}
	seen("now()-interval '29 minutes'")
	s.want(s.send("GET", "/v1/me/notifications", ""), 200, "")
	if !seen("") {
		t.Fatal("looking for news kept the session open")
	}
	s.want(s.send("GET", "/v1/me/notification-settings", ""), 200, "")
	if seen("") {
		t.Fatal("opening a page must keep the session open")
	}
	seen("now()-interval '31 minutes'")
	s.want(s.send("GET", "/v1/me/notifications", ""), 401, "unauthenticated")
}

func TestNotificationSettings(t *testing.T) {
	s := newSite(t, "local")
	const path = "/v1/me/notification-settings"
	s.want(s.signIn(s.person(), goodPassword), 200, "")
	value := func(r response, topic string) any {
		t.Helper()
		s.want(r, 200, "")
		for _, x := range r.Body["items"].([]any) {
			if m := x.(map[string]any); m["topic"] == topic {
				return m["email"]
			}
		}
		return nil
	}
	if r := s.send("GET", path, ""); value(r, "approvals") != true || value(r, "payments") != false || value(r, "security") != nil {
		t.Fatal(r.Body)
	}
	for _, on := range []string{"false", "true", "false"} {
		if r := s.send("POST", path, `{"topic":"approvals","email":`+on+`}`); value(r, "approvals") != (on == "true") || value(r, "decisions") != true {
			t.Fatal(r.Body)
		}
	}
	s.want(s.send("POST", path, `{"topic":"security","email":false}`), 404, "not_found")
	s.want(s.send("POST", path, `{"topic":"approvals","email":false,"account_id":"x"}`), 400, "invalid_json")
}

func TestForgotPasswordRevealsNothing(t *testing.T) {
	s := newSite(t, "local")
	const path = "/v1/auth/forgot-password"
	known, unknown := s.person(), strings.ToLower(testdb.Key())+"@example.test"
	var answers []string
	for _, email := range []string{known, unknown} {
		x := s.other()
		for range 3 {
			r := x.send("POST", path, jsonBody("email", strings.ToUpper(email)))
			x.want(r, 200, "")
			answers = append(answers, r.Body["status"].(string))
		}
		x = s.other() // from another address: the limit protects the inbox
		x.want(x.send("POST", path, jsonBody("email", email)), 429, "too_many_attempts")
	}
	for _, a := range answers {
		if a != "requested" {
			t.Fatal(answers)
		}
	}
	// The limit is separate from signing in, so nobody can be locked out this way.
	s.want(s.signIn(known, goodPassword), 200, "")
	s.want(s.send("POST", path, jsonBody("email", "nonsense")), 422, "invalid_email")
}

func TestTheDeviceCookie(t *testing.T) {
	s := newSite(t, "staging")
	email := s.person()
	r := s.signIn(email, goodPassword)
	var c string
	for _, x := range r.Header.Values("Set-Cookie") {
		if strings.HasPrefix(x, "__Host-cf_device=") {
			c = x
		}
	}
	for _, part := range []string{"HttpOnly", "Secure", "SameSite=Strict", "Max-Age=31536000"} {
		if !strings.Contains(c, part) {
			t.Errorf("device cookie has no %s: %s", part, c)
		}
	}
	alerts := func() (n int) {
		if e := s.admin.QueryRow(context.Background(), "select count(*) from cufs.account_events v join cufs.accounts a on a.id=v.account_id where a.email=$1 and v.action='new_device'", email).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	first := s.device.Value
	s.want(s.signIn(email, goodPassword), 200, "")
	if alerts() != 0 || s.device.Value != first {
		t.Fatal("a known device was announced")
	}
	x := s.other()
	x.want(x.signIn(email, goodPassword), 200, "")
	if alerts() != 1 {
		t.Fatal("a new device was not announced")
	}
	// The device cookie alone opens nothing.
	x.cookie = &http.Cookie{Name: "__Host-cf_session", Value: x.device.Value}
	x.want(x.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
}
