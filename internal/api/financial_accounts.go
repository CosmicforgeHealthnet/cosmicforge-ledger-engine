package api

import (
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

func (s Service) currencies(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Currencies(r.Context(), principal(r))
	s.books(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) financialAccounts(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "type", "account_state", "currency", "reference")
	if !ok {
		return
	}
	q := r.URL.Query()
	out, total, e := s.Finance.Accounts(r.Context(), principal(r), store.AccountFilter{Type: q.Get("type"), State: q.Get("account_state"), Currency: q.Get("currency"), Reference: f.Reference, Limit: f.Limit, Offset: f.Offset})
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) financialAccount(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Account(r.Context(), principal(r), id)
		s.books(w, r, 200, out, e)
	}
}
func (s Service) accountPositions(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.AccountPositions(r.Context(), principal(r))
	s.books(w, r, 200, map[string]any{"items": out}, e)
}

// openAccount is also for an app's server, which opens accounts for its customers with its secret key.
func (s Service) openAccount(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.NewAccount
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_account")
		return
	}
	if !stepDone(w, r) {
		return
	}
	out, replay, e := s.Finance.OpenAccount(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}

// changeAccount answers with the account. When the change needs a second person, "waiting" says so.
func (s Service) changeAccount(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		key, ok := idempotencyKey(w, r)
		if !ok {
			return
		}
		reason, ok := s.reasonOnly(w, r)
		if !ok {
			return
		}
		if len(reason) > 200 {
			fail(w, r, 422, "invalid_reason")
			return
		}
		if !stepDone(w, r) {
			return
		}
		out, replay, e := s.Finance.ChangeAccount(r.Context(), principal(r), id, kind, reason, key)
		if e == nil {
			firstOrAgain(w, replay)
		}
		s.books(w, r, 200, out, e)
	}
}
func (s Service) accountChanges(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "account", "decision")
	if !ok {
		return
	}
	out, total, e := s.Finance.AccountChanges(r.Context(), principal(r), r.URL.Query().Get("account"), r.URL.Query().Get("decision"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) decideAccountChange(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideAccountChange(r.Context(), principal(r), id, decision, reason)
		s.books(w, r, 200, out, e)
	}
}
func (s Service) accountMoves(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "account", "move_state")
	if !ok {
		return
	}
	out, total, e := s.Finance.AccountMoves(r.Context(), principal(r), r.URL.Query().Get("account"), r.URL.Query().Get("move_state"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) moveMoney(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, ok := idempotencyKey(w, r)
		var in financial.NewMove
		if !ok || !decode(w, r, &in) {
			return
		}
		if in.Kind = kind; in.Validate() != nil {
			fail(w, r, 422, "invalid_account_move")
			return
		}
		if !stepDone(w, r) {
			return
		}
		out, replay, e := s.Finance.MoveMoney(r.Context(), principal(r), in, key)
		status := 0
		if e == nil {
			status = firstOrAgain(w, replay)
		}
		s.books(w, r, status, out, e)
	}
}
func (s Service) decideAccountMove(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideMove(r.Context(), principal(r), id, decision, reason)
		s.books(w, r, 200, out, e)
	}
}
