package api

import (
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
)

// mandates lists the permissions that were lent: owners and auditors see all, everybody else their own.
func (s Service) mandates(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "lent")
	if !ok {
		return
	}
	out, total, e := s.Finance.Mandates(r.Context(), principal(r), r.URL.Query().Get("lent"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) mandate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.Mandate(r.Context(), principal(r), id)
	s.books(w, r, 200, out, e)
}
func (s Service) lend(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.NewMandate
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate(time.Now()) != nil {
		fail(w, r, 422, "invalid_mandate")
		return
	}
	if !verified(w, r) {
		return
	}
	out, replay, e := s.Finance.Lend(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}

// takeBack needs no second step: it only takes something away, and may be urgent.
func (s Service) takeBack(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	reason, ok := s.reasonOnly(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.TakeBack(r.Context(), principal(r), id, reason)
	s.books(w, r, 200, out, e)
}
