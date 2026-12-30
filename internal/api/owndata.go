package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// ownDone answers what went wrong with a request about the person's own account.
func (s Service) ownDone(w http.ResponseWriter, r *http.Request, e error) bool {
	switch {
	case errors.Is(e, store.ErrCodeInvalid):
		fail(w, r, 422, "code_invalid")
	case errors.Is(e, store.ErrLastOwner):
		fail(w, r, 409, "last_owner")
	default:
		return s.done(w, r, e)
	}
	return false
}
func (s Service) myData(w http.ResponseWriter, r *http.Request) {
	id, token, ok := s.mine(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !s.mayGuess(w, r, "my-data:"+id, 10) {
		return
	}
	out, e := s.Accounts.MyData(r.Context(), token)
	if s.ownDone(w, r, e) {
		write(w, 200, map[string]any{"made_at": time.Now().UTC(), "data": out})
	}
}

// changeEmail answers the same whether or not the address has an account. Only the email there tells.
func (s Service) changeEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	id, token, ok := s.mine(w, r)
	if !ok || !decode(w, r, &in) {
		return
	}
	email, ok := store.Email(in.Email)
	if !ok {
		fail(w, r, 422, "invalid_email")
		return
	}
	// One address is also protected from many accounts.
	if !s.mayGuess(w, r, "email-change:"+id, 5) || !s.mayGuess(w, r, "email-change-"+guessKey(email), 3) {
		return
	}
	if s.ownDone(w, r, s.Accounts.ChangeEmail(r.Context(), token, email)) {
		write(w, 200, map[string]string{"status": "requested"})
	}
}
func (s Service) confirmEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	id, token, ok := s.mine(w, r)
	if !ok || !decode(w, r, &in) || !s.mayGuess(w, r, "email-confirm:"+id, 15) {
		return
	}
	email, e := s.Accounts.ConfirmEmail(r.Context(), token, strings.TrimSpace(in.Code))
	if s.ownDone(w, r, e) {
		write(w, 200, map[string]string{"email": email})
	}
}
func (s Service) closeAccount(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	id, token, ok := s.mine(w, r)
	if !ok || !decode(w, r, &in) || !s.mayGuess(w, r, "close-account:"+id, 10) {
		return
	}
	email, _ := store.Email(in.Email)
	if s.ownDone(w, r, s.Accounts.CloseAccount(r.Context(), token, email)) {
		http.SetCookie(w, s.cookie(""))
		device := s.device("")
		device.MaxAge = -1
		http.SetCookie(w, device)
		write(w, 200, map[string]string{"status": "closed"})
	}
}
func (s Service) staffProofs(w http.ResponseWriter, r *http.Request, session string) {
	q := r.URL.Query()
	out, e := s.Accounts.Proofs(r.Context(), session, q.Get("merchant"), q.Get("state"))
	s.staffAnswer(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) recordProof(w http.ResponseWriter, r *http.Request, session string) {
	var in store.NewProof
	if decode(w, r, &in) {
		id, e := s.Accounts.RecordProof(r.Context(), session, in)
		s.staffAnswer(w, r, 201, map[string]string{"id": id}, e)
	}
}
func (s Service) confirmProof(w http.ResponseWriter, r *http.Request, session string) {
	if id, ok := pathID(w, r); ok && decode(w, r, &struct{}{}) {
		s.staffAnswer(w, r, 200, map[string]string{"status": "confirmed"}, s.Accounts.ConfirmProof(r.Context(), session, id))
	}
}
func (s Service) withdrawProof(w http.ResponseWriter, r *http.Request, session string) {
	if id, reason, ok := staffReason(w, r); ok {
		s.staffAnswer(w, r, 200, map[string]string{"status": "withdrawn"}, s.Accounts.WithdrawProof(r.Context(), session, id, reason))
	}
}
func (s Service) shopProofs(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.ShopProofs(r.Context(), principal(r))
	s.privacyAnswer(w, r, 200, map[string]any{"items": out}, e)
}
