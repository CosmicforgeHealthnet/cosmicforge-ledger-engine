package api

import (
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
)

// cancelRequest stops a refund or transfer that was not sent yet. The store decides who may do it.
func (s Service) cancelRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	reason, ok := s.reasonOnly(w, r)
	if !ok || !stepDone(w, r) {
		return
	}
	out, e := s.Finance.Cancel(r.Context(), principal(r), id, reason)
	s.books(w, r, 200, out, e)
}

// changeRequest closes a refund or transfer and asks for another one in its place.
func (s Service) changeRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r)
	var in financial.Change
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_change")
		return
	}
	if !stepDone(w, r) || !s.allowedAt(w, r, "payouts:"+principal(r).TenantID, payoutsPerHour, time.Hour) {
		return
	}
	out, replay, e := s.Finance.Change(r.Context(), principal(r), id, in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}
