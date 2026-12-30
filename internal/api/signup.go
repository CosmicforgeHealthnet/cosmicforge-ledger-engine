package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/cosmicforge-fintech/cufs/internal/password"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// signUp answers the same whether or not the email already has an account. Only the email tells.
func (s Service) signUp(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Business string `json:"business_name"`
		Email    string `json:"email"`
		Password string `json:"password"`
		// Personal is somebody who wants to sign in to CosmicForge apps and has no shop.
		Personal bool `json:"personal"`
	}
	if !decode(w, r, &in) {
		return
	}
	email, ok := store.Email(in.Email)
	if !ok {
		fail(w, r, 422, "invalid_email")
		return
	}
	// Checked before the limits, so that correcting a form does not use up the tries.
	if _, ok = store.BusinessName(in.Business); ok == in.Personal || (in.Personal && in.Business != "") {
		fail(w, r, 422, "invalid_business_name")
		return
	}
	if password.Check(in.Password, email) != nil {
		fail(w, r, 422, "weak_password")
		return
	}
	if !s.mayGuess(w, r, "sign-up-client:"+client(r), 10) || !s.mayGuess(w, r, "sign-up-"+guessKey(email), 3) {
		return
	}
	if e := s.Accounts.SignUp(r.Context(), in.Business, email, in.Password); e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]string{"status": "requested"})
}

func (s Service) confirmSignUp(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) {
		return
	}
	code := strings.TrimSpace(in.Code)
	if len(code) != store.SecretLength || len(in.Password) > 1024 {
		fail(w, r, 422, "code_invalid")
		return
	}
	if !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) || !s.mayGuess(w, r, "confirm:"+store.Digest(code), guessesPerEmail) {
		return
	}
	device := s.knownDevice(r)
	who, token, e := s.Accounts.ConfirmSignUp(r.Context(), code, in.Password, device.Value, browser(r))
	switch {
	case errors.Is(e, store.ErrCodeInvalid):
		fail(w, r, 422, "code_invalid")
	case errors.Is(e, store.ErrWrongPassword):
		fail(w, r, 422, "wrong_password")
	case e != nil:
		s.respondErr(w, r, e)
	default:
		s.signedIn(w, r, token, device)
		write(w, 200, who)
	}
}
