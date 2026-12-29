package api

import (
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
)

// createPlan asks for steps that belong together. A shop's server may ask with its secret key; a person approves.
func (s Service) createPlan(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.NewPlan
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_plan")
		return
	}
	if !stepDone(w, r) || !s.allowedAt(w, r, "payouts:"+principal(r).TenantID, payoutsPerHour, time.Hour) {
		return
	}
	out, replay, e := s.Finance.CreatePlan(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}
func (s Service) plans(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "progress")
	if !ok {
		return
	}
	out, total, e := s.Finance.Plans(r.Context(), principal(r), r.URL.Query().Get("progress"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) plan(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Plan(r.Context(), principal(r), id)
		s.books(w, r, 200, out, e)
	}
}
func (s Service) decidePlan(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecidePlan(r.Context(), principal(r), id, decision, reason)
		s.books(w, r, 200, out, e)
	}
}
