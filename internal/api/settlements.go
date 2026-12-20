package api

import (
	"errors"
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

func (s Service) settlements(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "q", "status", "from", "to")
	if !ok {
		return
	}
	out, total, e := s.Finance.Settlements(r.Context(), principal(r), store.SettlementFilter{Query: f.Query, State: r.URL.Query().Get("status"), From: f.From, To: f.To, Limit: f.Limit, Offset: f.Offset})
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset})
}
func (s Service) settlement(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Settlement(r.Context(), principal(r), id)
		s.settled(w, r, out, e)
	}
}

// settlementPayments also accepts the day on which an open batch is due.
func (s Service) settlementPayments(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !financial.ValidID(id) && !day(id) {
		fail(w, r, 404, "not_found")
		return
	}
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	out, total, e := s.Finance.SettlementPayments(r.Context(), principal(r), id, limit, offset)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": limit, "offset": offset})
}
func (s Service) settled(w http.ResponseWriter, r *http.Request, out store.Settlement, e error) {
	switch {
	case e == nil:
		write(w, 200, out)
	case errors.Is(e, store.ErrNothingToSettle):
		fail(w, r, 409, "nothing_to_settle")
	case errors.Is(e, store.ErrNoBankAccount):
		fail(w, r, 409, "no_bank_account")
	case errors.Is(e, store.ErrSettlementChanged):
		fail(w, r, 409, "settlement_changed")
	default:
		s.respondErr(w, r, e)
	}
}
func (s Service) paySettlement(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Amount string `json:"amount_minor"`
	}
	if !decode(w, r, &in) || !verified(w, r) {
		return
	}
	out, e := s.Finance.PaySettlement(r.Context(), principal(r), in.Amount)
	s.settled(w, r, out, e)
}
func (s Service) matchSettlement(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.MatchSettlement(r.Context(), principal(r), id)
		s.settled(w, r, out, e)
	}
}
