package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/password"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// Invitations send email to any address, so a shop cannot send many, nor many shops to one person.
const (
	invitesPerShop  = 30
	invitesPerEmail = 5
)

func (s Service) team(w http.ResponseWriter, r *http.Request) {
	token, ok := s.session(w, r)
	if !ok {
		return
	}
	members, invited, e := s.Accounts.Team(r.Context(), token, principal(r).TenantID)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"members": members, "invitations": invited})
}

// changed answers a change of the team.
func (s Service) changed(w http.ResponseWriter, r *http.Request, e error) {
	switch {
	case e == nil:
		write(w, 200, map[string]string{"status": "done"})
	case errors.Is(e, store.ErrAlreadyMember):
		fail(w, r, 409, "already_member")
	case errors.Is(e, store.ErrLastOwner):
		fail(w, r, 409, "last_owner")
	default:
		s.respondErr(w, r, e)
	}
}

// owner gives the session of somebody who may change the team now.
func (s Service) owner(w http.ResponseWriter, r *http.Request) (string, bool) {
	token, ok := s.session(w, r)
	return token, ok && verified(w, r)
}
func (s Service) invite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if !decode(w, r, &in) {
		return
	}
	email, ok := store.Email(in.Email)
	if !ok {
		fail(w, r, 422, "invalid_email")
		return
	}
	if !slices.Contains(store.Roles, in.Role) {
		fail(w, r, 422, "invalid_role")
		return
	}
	token, ok := s.owner(w, r)
	shop := principal(r).TenantID
	if !ok || !s.mayGuessFor(w, r, "invite:"+shop, invitesPerShop, 24*time.Hour) || !s.mayGuessFor(w, r, "invite-"+guessKey(email), invitesPerEmail, 24*time.Hour) {
		return
	}
	s.changed(w, r, s.Accounts.InviteMember(r.Context(), token, shop, email, in.Role))
}
func (s Service) cancelInvitation(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if token, ok := s.owner(w, r); ok {
		s.changed(w, r, s.Accounts.CancelInvitation(r.Context(), token, principal(r).TenantID, id))
	}
}
func (s Service) changeRole(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		Role string `json:"role"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if !slices.Contains(store.Roles, in.Role) {
		fail(w, r, 422, "invalid_role")
		return
	}
	if token, ok := s.owner(w, r); ok {
		s.changed(w, r, s.Accounts.ChangeMember(r.Context(), token, principal(r).TenantID, id, in.Role))
	}
}
func (s Service) removeMember(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if token, ok := s.owner(w, r); ok {
		s.changed(w, r, s.Accounts.ChangeMember(r.Context(), token, principal(r).TenantID, id, ""))
	}
}

// openInvitation shows an invitation to whoever has its link. It is a POST so that the code stays out of addresses.
func (s Service) openInvitation(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &in) || !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) {
		return
	}
	out, e := s.Accounts.OpenInvitation(r.Context(), strings.TrimSpace(in.Code))
	if s.joined(w, r, e) {
		write(w, 200, out)
	}
}
func (s Service) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !decode(w, r, &in) || !s.mayGuess(w, r, "client:"+client(r), guessesPerClient) {
		return
	}
	if len(in.Password) > 1024 {
		fail(w, r, 422, "weak_password")
		return
	}
	device := s.knownDevice(r)
	out, e := s.Accounts.AcceptInvitation(r.Context(), strings.TrimSpace(in.Code), in.Password, device.Value, browser(r))
	if !s.joined(w, r, e) {
		return
	}
	if out.Token != "" {
		http.SetCookie(w, s.cookie(out.Token))
		http.SetCookie(w, device)
	}
	write(w, 200, map[string]any{"email": out.Account.Email, "actor": out.Account.Actor, "merchant_id": out.Shop, "signed_in": out.Token != ""})
}
func (s Service) joined(w http.ResponseWriter, r *http.Request, e error) bool {
	switch {
	case e == nil:
		return true
	case errors.Is(e, store.ErrCodeInvalid):
		fail(w, r, 422, "invitation_ended")
	case errors.Is(e, store.ErrNeedsPassword), errors.Is(e, password.ErrWeak):
		fail(w, r, 422, "weak_password")
	default:
		s.respondErr(w, r, e)
	}
	return false
}
