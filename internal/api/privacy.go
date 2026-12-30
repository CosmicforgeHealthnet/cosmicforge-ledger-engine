package api

import (
	"errors"
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/store"
)

func (s Service) privacyAnswer(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrStillInUse):
		fail(w, r, 409, "still_in_use")
	case errors.Is(e, store.ErrMustBeKept):
		fail(w, r, 409, "must_be_kept")
	default:
		s.respondErr(w, r, e)
	}
}
func (s Service) consentPurposes(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Purposes(r.Context(), principal(r))
	s.privacyAnswer(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) consents(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Consents(r.Context(), principal(r), id)
		s.privacyAnswer(w, r, 200, map[string]any{"items": out}, e)
	}
}
func (s Service) giveConsent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in store.NewConsent
	if ok && decode(w, r, &in) {
		out, e := s.Finance.GiveConsent(r.Context(), principal(r), id, in)
		s.privacyAnswer(w, r, 201, out, e)
	}
}
func (s Service) withdrawConsent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if ok && decode(w, r, &struct{}{}) && stepDone(w, r) {
		out, e := s.Finance.WithdrawConsent(r.Context(), principal(r), id)
		s.privacyAnswer(w, r, 200, out, e)
	}
}
func (s Service) exportCustomer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if reason, ok := s.reason(w, r); ok {
		out, e := s.Finance.ExportCustomer(r.Context(), principal(r), id, reason)
		s.privacyAnswer(w, r, 200, out, e)
	}
}
func (s Service) correctCustomer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in store.Correction
	if ok && decode(w, r, &in) && verified(w, r) {
		out, e := s.Finance.CorrectCustomer(r.Context(), principal(r), id, in)
		s.privacyAnswer(w, r, 200, out, e)
	}
}
func (s Service) eraseCustomer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if reason, ok := s.reason(w, r); ok {
		out, e := s.Finance.EraseCustomer(r.Context(), principal(r), id, reason)
		s.privacyAnswer(w, r, 200, out, e)
	}
}
func (s Service) eraseCheckout(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if reason, ok := s.reason(w, r); ok {
		out, e := s.Finance.EraseCheckout(r.Context(), principal(r), id, reason)
		s.privacyAnswer(w, r, 200, out, e)
	}
}
func (s Service) privacyRequests(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "customer")
	if !ok {
		return
	}
	out, total, e := s.Finance.PrivacyRequests(r.Context(), principal(r), f.Customer, f.Limit, f.Offset)
	s.privacyAnswer(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}

// Legal holds, for staff of compliance.
func (s Service) holds(w http.ResponseWriter, r *http.Request, session string) {
	state := r.URL.Query().Get("state")
	if state != "" && state != "open" && state != "all" {
		s.respondErr(w, r, store.ErrInvalid)
		return
	}
	out, e := s.Accounts.Holds(r.Context(), session, state == "all")
	s.staffAnswer(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) setHold(w http.ResponseWriter, r *http.Request, session string) {
	var in store.NewHold
	if decode(w, r, &in) {
		id, e := s.Accounts.SetHold(r.Context(), session, in)
		s.staffAnswer(w, r, 201, map[string]string{"id": id}, e)
	}
}
func (s Service) endHold(w http.ResponseWriter, r *http.Request, session string) {
	if id, reason, ok := staffReason(w, r); ok {
		s.staffAnswer(w, r, 200, map[string]string{"status": "ended"}, s.Accounts.EndHold(r.Context(), session, id, reason))
	}
}
