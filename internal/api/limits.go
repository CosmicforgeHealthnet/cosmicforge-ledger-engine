package api

import (
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
)

func (s Service) limits(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Limits(r.Context(), principal(r))
	s.books(w, r, 200, out, e)
}
func (s Service) limitRequests(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "decision")
	if !ok {
		return
	}
	out, total, e := s.Finance.LimitRequests(r.Context(), principal(r), r.URL.Query().Get("decision"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) requestLimit(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.NewLimit
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_limit")
		return
	}
	if !stepDone(w, r) {
		return
	}
	out, replay, e := s.Finance.RequestLimit(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}
func (s Service) decideLimit(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideLimit(r.Context(), principal(r), id, decision, reason)
		s.books(w, r, 200, out, e)
	}
}
