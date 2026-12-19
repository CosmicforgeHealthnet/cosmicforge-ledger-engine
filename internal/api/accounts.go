package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/password"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

const (
	guessWindow      = 15 * time.Minute
	guessesPerEmail  = 5
	guessesPerClient = 50
)

// cookie holds the session token where scripts in the browser cannot read it. The __Host- prefix stops
// other sites on our domain from setting it, but needs HTTPS, which a developer's computer does not have.
func (s Service) cookie(value string) *http.Cookie {
	c := &http.Cookie{Name: "__Host-cf_session", Value: value, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode}
	if s.Environment == "local" {
		c.Name, c.Secure = "cf_session", false
	}
	if value == "" {
		c.MaxAge = -1
	}
	return c
}

// device recognises a browser that has signed in before. It gives no access by itself.
func (s Service) device(value string) *http.Cookie {
	c := s.cookie(value)
	c.Name = strings.Replace(c.Name, "session", "device", 1)
	c.MaxAge = 365 * 24 * 60 * 60
	return c
}

// knownDevice keeps the browser's value, or gives it a new one.
func (s Service) knownDevice(r *http.Request) *http.Cookie {
	device := s.device("")
	if c, e := r.Cookie(device.Name); e == nil && len(c.Value) == store.SecretLength {
		device.Value = c.Value
	} else {
		device.Value = store.NewSecret()
	}
	return device
}

// credentials finds the request's login, or answers 401: the session cookie, or a local developer's token.
func (s Service) credentials(w http.ResponseWriter, r *http.Request) (identity.Verifier, string, bool) {
	if len(r.Header.Values("Authorization")) > 0 {
		if s.Auth == nil {
			fail(w, r, 401, "unauthenticated")
			return nil, "", false
		}
		token, ok := bearer(w, r)
		return s.Auth, token, ok
	}
	token, ok := s.session(w, r)
	return s.Accounts, token, ok
}
func (s Service) session(w http.ResponseWriter, r *http.Request) (string, bool) {
	c, e := r.Cookie(s.cookie("").Name)
	if e != nil || len(c.Value) != store.SecretLength {
		fail(w, r, 401, "unauthenticated")
		return "", false
	}
	// Browsers attach cookies by themselves, so a change must also name the page it comes from.
	// The middleware has already refused every origin except our own web app.
	if r.Method != http.MethodGet && r.Header.Get("Origin") == "" {
		fail(w, r, 403, "origin_required")
		return "", false
	}
	return c.Value, true
}

// client is the visitor's address: the last one in the header, which our own gateway sets.
// Anything before it was sent by the visitor and proves nothing.
func client(r *http.Request) string {
	if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
		all := strings.Split(v[len(v)-1], ",")
		if ip := net.ParseIP(strings.TrimSpace(all[len(all)-1])); ip != nil {
			return network(ip)
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil {
		return network(ip)
	}
	return "unknown"
}

// network treats an IPv6 /64 as one visitor, because one connection usually owns all of it.
func network(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}
func guessKey(email string) string {
	h := sha256.Sum256([]byte(email))
	return "sign-in:" + hex.EncodeToString(h[:])
}

// mayGuess counts an attempt before it is made, so simultaneous attempts cannot get past the limit.
func (s Service) mayGuess(w http.ResponseWriter, r *http.Request, key string, limit int) bool {
	return s.mayGuessFor(w, r, key, limit, guessWindow)
}
func (s Service) mayGuessFor(w http.ResponseWriter, r *http.Request, key string, limit int, window time.Duration) bool {
	ok, e := s.Limit.AllowFor(r.Context(), key, limit, window)
	if e != nil {
		s.logFailure(r, "rate_limit_unavailable", e)
		fail(w, r, 503, "rate_limit_unavailable")
		return false
	}
	if !ok {
		s.Metrics.Rejected.Add(1)
		w.Header().Set("Retry-After", strconv.Itoa(int(window.Seconds())))
		fail(w, r, 429, "too_many_attempts")
	}
	return ok
}
func (s Service) signIn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	email, ok := store.Email(in.Email)
	if !ok || in.Password == "" || len(in.Password) > 1024 {
		fail(w, r, 401, "wrong_login")
		return
	}
	// The limit also applies to emails without an account, so it does not show which ones exist.
	if !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) || !s.mayGuess(w, r, guessKey(email), guessesPerEmail) {
		return
	}
	device := s.knownDevice(r)
	who, token, step, e := s.Accounts.SignIn(r.Context(), email, in.Password, device.Value, browser(r))
	if errors.Is(e, store.ErrWrongLogin) {
		fail(w, r, 401, "wrong_login")
		return
	}
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	if step != nil {
		// The count of passwords goes on until the code is right, so it also limits emails with codes.
		write(w, 200, step)
		return
	}
	if e = s.Limit.Reset(r.Context(), guessKey(email)); e != nil {
		s.logFailure(r, "rate_limit_unavailable", e) // the person is signed in all the same
	}
	http.SetCookie(w, s.cookie(token))
	http.SetCookie(w, device)
	write(w, 200, who)
}
func (s Service) whoAmI(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		return
	}
	who, e := s.Accounts.Session(r.Context(), token)
	if e != nil {
		s.identityErr(w, r, e)
		return
	}
	write(w, 200, who)
}
func (s Service) signOut(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		return
	}
	if e := s.Accounts.SignOut(r.Context(), token); e != nil {
		s.respondErr(w, r, e)
		return
	}
	http.SetCookie(w, s.cookie(""))
	write(w, 200, map[string]string{"status": "signed_out"})
}
func (s Service) setPassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) || !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) {
		return
	}
	switch e := s.Accounts.SetPassword(r.Context(), strings.TrimSpace(in.Code), in.Password); {
	case errors.Is(e, store.ErrCodeInvalid):
		fail(w, r, 422, "code_invalid")
	case errors.Is(e, password.ErrWeak):
		fail(w, r, 422, "weak_password")
	case e != nil:
		s.respondErr(w, r, e)
	default:
		write(w, 200, map[string]string{"status": "password_set"})
	}
}
