package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"rsc.io/qr"
)

// A challenge allows five tries. These limits follow the account, for someone who knows the password and
// keeps starting again.
const (
	codesPerWindow = 10
	codesPerDay    = 50
)

// done answers the errors of the second step.
func (s Service) done(w http.ResponseWriter, r *http.Request, e error) bool {
	switch {
	case e == nil:
		return true
	case errors.Is(e, store.ErrCodeWrong):
		fail(w, r, 422, "code_wrong")
	case errors.Is(e, store.ErrCodeEnded):
		fail(w, r, 422, "code_ended")
	case errors.Is(e, store.ErrNotFresh):
		fail(w, r, 403, "second_step_required")
	default:
		s.respondErr(w, r, e)
	}
	return false
}

// checkStep checks a code. The session is a new one when signing in, and the current one otherwise.
func (s Service) checkStep(w http.ResponseWriter, r *http.Request, challenge, code, session string, d store.Device) (store.Account, bool) {
	var none store.Account
	if len(challenge) != store.SecretLength || len(code) > 64 {
		fail(w, r, 422, "code_ended")
		return none, false
	}
	if !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) {
		return none, false
	}
	g, e := s.Accounts.Try(r.Context(), challenge)
	if !s.done(w, r, e) {
		return none, false
	}
	window, day := "code:"+g.Account, "code-day:"+g.Account
	if !s.mayGuessFor(w, r, day, codesPerDay, 24*time.Hour) || !s.mayGuess(w, r, window, codesPerWindow) {
		return none, false
	}
	who, e := s.Accounts.Finish(r.Context(), g, code, session, d)
	if !s.done(w, r, e) {
		return none, false
	}
	for _, key := range []string{window, day, guessKey(who.Email)} {
		if e = s.Limit.Reset(r.Context(), key); e != nil {
			s.logFailure(r, "rate_limit_unavailable", e) // the code was right all the same
		}
	}
	return who, true
}
func (s Service) finishSignIn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Challenge string `json:"challenge"`
		Code      string `json:"code"`
		Trust     bool   `json:"trust"`
	}
	if !decode(w, r, &in) {
		return
	}
	device, token := s.knownDevice(r), store.NewSecret()
	who, ok := s.checkStep(w, r, in.Challenge, in.Code, token, store.Device{Value: device.Value, Browser: browser(r), Trust: in.Trust})
	if !ok {
		return
	}
	http.SetCookie(w, s.cookie(token))
	http.SetCookie(w, device)
	write(w, 200, who)
}
func (s Service) sendCodeAgain(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Challenge string `json:"challenge"`
	}
	if !decode(w, r, &in) || !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) || !s.mayGuess(w, r, "code-again:"+store.Digest(in.Challenge), 3) {
		return
	}
	if s.done(w, r, s.Accounts.SendAgain(r.Context(), in.Challenge)) {
		write(w, 200, map[string]string{"status": "sent"})
	}
}

// mine is me for the person's own security; it also gives the session's token.
func (s Service) mine(w http.ResponseWriter, r *http.Request) (id, token string, ok bool) {
	if id, ok = s.me(w, r, true); ok {
		token, ok = s.session(w, r)
	}
	return id, token, ok
}
func (s Service) beginConfirm(w http.ResponseWriter, r *http.Request) {
	id, token, ok := s.mine(w, r)
	if !ok || !s.mayGuess(w, r, "code-begin:"+id, 15) {
		return
	}
	step, e := s.Accounts.BeginConfirm(r.Context(), token)
	if s.done(w, r, e) {
		write(w, 200, step)
	}
}
func (s Service) finishConfirm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Challenge string `json:"challenge"`
		Code      string `json:"code"`
	}
	_, token, ok := s.mine(w, r)
	if !ok || !decode(w, r, &in) {
		return
	}
	if _, ok = s.checkStep(w, r, in.Challenge, in.Code, token, store.Device{Browser: browser(r)}); ok {
		write(w, 200, map[string]string{"status": "confirmed"})
	}
}
func (s Service) security(w http.ResponseWriter, r *http.Request) {
	id, ok := s.me(w, r, true)
	if !ok {
		return
	}
	out, e := s.Accounts.Security(r.Context(), id)
	if s.done(w, r, e) {
		write(w, 200, out)
	}
}
func (s Service) startAuthenticator(w http.ResponseWriter, r *http.Request) {
	id, token, ok := s.mine(w, r)
	if !ok {
		return
	}
	who, e := s.Accounts.Session(r.Context(), token)
	if e != nil {
		s.identityErr(w, r, e)
		return
	}
	secret, e := s.Accounts.StartAuthenticator(r.Context(), token, id)
	if !s.done(w, r, e) {
		return
	}
	issuer := "CosmicForge Pay"
	if s.Environment != "production" {
		issuer += " (" + s.Environment + ")"
	}
	code, e := qr.Encode(secondstep.URI(secret, issuer, who.Email), qr.M)
	if !s.done(w, r, e) {
		return
	}
	// The page draws this path itself, so the secret never goes to a picture service or into an address.
	var path strings.Builder
	for y := range code.Size {
		for x := range code.Size {
			if code.Black(x, y) {
				path.WriteString("M" + strconv.Itoa(x) + " " + strconv.Itoa(y) + "h1v1h-1z")
			}
		}
	}
	write(w, 200, map[string]any{"secret": secondstep.Text(secret), "qr": map[string]any{"size": code.Size, "path": path.String()}})
}
func (s Service) confirmAuthenticator(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	id, token, ok := s.mine(w, r)
	if !ok || !decode(w, r, &in) || !s.mayGuess(w, r, "code-setup:"+id, 20) {
		return
	}
	codes, e := s.Accounts.ConfirmAuthenticator(r.Context(), token, id, in.Code)
	if s.done(w, r, e) {
		write(w, 200, map[string]any{"backup_codes": codes})
	}
}
func (s Service) removeAuthenticator(w http.ResponseWriter, r *http.Request) {
	_, token, ok := s.mine(w, r)
	if ok && s.done(w, r, s.Accounts.RemoveAuthenticator(r.Context(), token)) {
		write(w, 200, map[string]string{"status": "removed"})
	}
}
func (s Service) newBackupCodes(w http.ResponseWriter, r *http.Request) {
	id, token, ok := s.mine(w, r)
	if !ok {
		return
	}
	codes, e := s.Accounts.NewBackupCodes(r.Context(), token, id)
	if s.done(w, r, e) {
		write(w, 200, map[string]any{"backup_codes": codes})
	}
}

// verified refuses an important action without a recent second step, so a stolen session cannot use it.
func verified(w http.ResponseWriter, r *http.Request) bool {
	if !principal(r).Verified {
		fail(w, r, 403, "second_step_required")
		return false
	}
	return true
}
