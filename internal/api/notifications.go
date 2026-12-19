package api

import (
	"net/http"
	"strings"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// me finds the signed-in account. The app's own regular checks must not keep a session open: active says
// whether this request is something the person did.
func (s Service) me(w http.ResponseWriter, r *http.Request, active bool) (string, bool) {
	token, ok := s.session(w, r)
	if !ok {
		return "", false
	}
	find := s.Accounts.Peek
	if active {
		find = s.Accounts.Touch
	}
	id, e := find(r.Context(), token)
	if e != nil {
		s.identityErr(w, r, e)
		return "", false
	}
	return id, s.allowed(w, r, "account:"+id)
}
func (s Service) notifications(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	id, ok := s.me(w, r, false)
	if !ok {
		return
	}
	items, unread, e := s.Accounts.Notifications(r.Context(), id, limit, offset)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": items, "unread": unread, "limit": limit, "offset": offset})
}
func (s Service) markRead(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	id, ok := s.me(w, r, true)
	if !ok || !decode(w, r, &in) {
		return
	}
	if !financial.ValidID(in.ID) {
		fail(w, r, 404, "not_found")
		return
	}
	if e := s.Accounts.MarkRead(r.Context(), id, in.ID, in.All); e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]string{"status": "read"})
}
func (s Service) settings(w http.ResponseWriter, r *http.Request) {
	id, ok := s.me(w, r, true)
	if !ok {
		return
	}
	s.writeSettings(w, r, id)
}
func (s Service) writeSettings(w http.ResponseWriter, r *http.Request, id string) {
	out, e := s.Accounts.Settings(r.Context(), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out})
}
func (s Service) changeSetting(w http.ResponseWriter, r *http.Request) {
	var in store.Setting
	id, ok := s.me(w, r, true)
	if !ok || !decode(w, r, &in) {
		return
	}
	if e := s.Accounts.Set(r.Context(), id, in); e != nil {
		s.respondErr(w, r, e)
		return
	}
	s.writeSettings(w, r, id)
}

// forgotPassword answers the same for every email, so it does not show which ones have an account.
func (s Service) forgotPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if !decode(w, r, &in) {
		return
	}
	email, ok := store.Email(in.Email)
	if !ok {
		fail(w, r, 422, "invalid_email")
		return
	}
	if !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) || !s.mayGuess(w, r, "forgot-"+guessKey(email), 3) {
		return
	}
	if e := s.Accounts.RequestPassword(r.Context(), email); e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]string{"status": "requested"})
}

// browser gives a short, safe description of a device, such as "Chrome on Windows".
func browser(r *http.Request) string {
	ua, name, system := r.UserAgent(), "A browser", ""
	for _, x := range [][2]string{{"Edg", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"FxiOS/", "Firefox"}, {"CriOS/", "Chrome"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}} {
		if strings.Contains(ua, x[0]) {
			name = x[1]
			break
		}
	}
	for _, x := range [][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Windows", "Windows"}, {"Mac OS X", "Mac"}, {"Linux", "Linux"}} {
		if strings.Contains(ua, x[0]) {
			system = " on " + x[1]
			break
		}
	}
	return name + system
}
