package api

import (
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
)

func (s Service) approvalRules(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "decision")
	if !ok {
		return
	}
	out, total, e := s.Finance.ApprovalRules(r.Context(), principal(r), r.URL.Query().Get("decision"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) requestApprovalRule(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.NewApprovalRule
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_approval_rule")
		return
	}
	if !stepDone(w, r) {
		return
	}
	out, replay, e := s.Finance.RequestApprovalRule(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}
func (s Service) decideApprovalRule(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideApprovalRule(r.Context(), principal(r), id, decision, reason)
		s.books(w, r, 200, out, e)
	}
}
