package api_test

import "testing"

func TestAPersonSeesAndEndsTheirOtherSessions(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	s.signIn(email, goodPassword)
	phone := s.other()
	const agent = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1"
	c := phone.password(email, "email")
	phone.keep(phone.send("POST", "/v1/auth/second-step", jsonBody("challenge", c, "code", phone.codeFor(c)), "User-Agent", agent))
	stranger := s.other()
	other := stranger.person()
	stranger.signIn(other, goodPassword)

	list := func(x *site) []map[string]any {
		r := x.send("GET", "/v1/me/sessions", "")
		x.want(r, 200, "")
		out := []map[string]any{}
		for _, i := range r.Body["items"].([]any) {
			out = append(out, i.(map[string]any))
		}
		return out
	}
	got := list(phone)
	if len(got) < 2 || got[0]["status"] != "current" || got[0]["browser"] != "Safari on iPhone" || got[1]["status"] != "active" {
		t.Fatal(got)
	}
	s.want(phone.send("POST", "/v1/me/sessions/close-others", "{}"), 200, "")
	s.want(s.send("GET", "/v1/auth/session", ""), 401, "unauthenticated")
	phone.want(phone.send("GET", "/v1/auth/session", ""), 200, "")
	stranger.want(stranger.send("GET", "/v1/auth/session", ""), 200, "") // nobody else's
	for _, x := range list(phone)[1:] {
		if x["status"] != "ended" {
			t.Fatal(x)
		}
	}
	if len(list(stranger)) != 1 {
		t.Fatal(list(stranger))
	}
	s.want(s.send("GET", "/v1/me/sessions", ""), 401, "unauthenticated")
	s.want(s.send("POST", "/v1/me/sessions/close-others", "{}"), 401, "unauthenticated")
}
