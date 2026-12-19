package api

import "net/http"

// signedIn gives the browser its new session. The name only helps its owner, so failing to store it is no reason to stop.
func (s Service) signedIn(w http.ResponseWriter, r *http.Request, token string, device *http.Cookie) {
	if e := s.Accounts.NameSession(r.Context(), token, browser(r)); e != nil {
		s.logFailure(r, "session_name", e)
	}
	http.SetCookie(w, s.cookie(token))
	http.SetCookie(w, device)
}
func (s Service) sessions(w http.ResponseWriter, r *http.Request) {
	_, token, ok := s.mine(w, r)
	if !ok {
		return
	}
	out, e := s.Accounts.Sessions(r.Context(), token)
	if s.done(w, r, e) {
		write(w, 200, map[string]any{"items": out})
	}
}

// closeOthers asks for no code: it only takes access away, and someone may need it in a hurry.
func (s Service) closeOthers(w http.ResponseWriter, r *http.Request) {
	_, token, ok := s.mine(w, r)
	if !ok {
		return
	}
	n, e := s.Accounts.CloseOtherSessions(r.Context(), token)
	if s.done(w, r, e) {
		write(w, 200, map[string]int{"closed": n})
	}
}
