package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// compared answers with the result, or with the code of an error that only the comparison with the bank has.
func (s Service) compared(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	for is, code := range map[error]string{store.ErrDayNotOver: "day_not_over", store.ErrStatementFollows: "statement_does_not_follow", store.ErrNoNewDays: "no_new_days", store.ErrLineMatched: "already_matched",
		store.ErrLineWaiting: "correction_waiting", store.ErrDifferentAmount: "different_amount", store.ErrCorrectionTheOther: "wrong_direction"} {
		if errors.Is(e, is) {
			fail(w, r, 409, code)
			return
		}
	}
	s.books(w, r, status, out, e)
}
func (s Service) bankStatements(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	out, total, e := s.Finance.BankStatements(r.Context(), principal(r), limit, offset)
	s.compared(w, r, 200, map[string]any{"items": out, "total": total, "limit": limit, "offset": offset}, e)
}
func (s Service) sampleBankStatement(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.SampleBankStatement(r.Context(), principal(r))
	s.compared(w, r, 200, out, e)
}
func (s Service) importBankStatement(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.BankStatement
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_bank_statement")
		return
	}
	if !verified(w, r) {
		return
	}
	out, replay, e := s.Finance.ImportBankStatement(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.compared(w, r, status, out, e)
}
func (s Service) bankLines(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	out, total, e := s.Finance.BankLines(r.Context(), principal(r), id, limit, offset)
	s.compared(w, r, 200, map[string]any{"items": out, "total": total, "limit": limit, "offset": offset}, e)
}

// lineMatch reads which line is meant and what a person says about it.
func lineMatch(w http.ResponseWriter, r *http.Request, correction bool) (id string, line int, in financial.LineMatch, ok bool) {
	if id, ok = pathID(w, r); !ok {
		return
	}
	line, e := strconv.Atoi(r.PathValue("line"))
	if e != nil || line < 1 || line > financial.MaxStatementLines {
		fail(w, r, 404, "not_found")
		return id, line, in, false
	}
	if !decode(w, r, &in) {
		return id, line, in, false
	}
	if in.Validate() != nil || correction != (in.Kind != "") {
		fail(w, r, 422, "invalid_match")
		return id, line, in, false
	}
	return id, line, in, verified(w, r)
}
func (s Service) matchBankLine(w http.ResponseWriter, r *http.Request) {
	if id, line, in, ok := lineMatch(w, r, false); ok {
		e := s.Finance.MatchBankLine(r.Context(), principal(r), id, line, in)
		s.compared(w, r, 200, map[string]any{"statement_id": id, "line": line, "entry_ids": in.EntryIDs}, e)
	}
}
func (s Service) correctBankLine(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	id, line, in, ok := lineMatch(w, r, true)
	if !ok {
		return
	}
	out, replay, e := s.Finance.CorrectBankLine(r.Context(), principal(r), id, line, in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.compared(w, r, status, out, e)
}
func (s Service) bankDifferences(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.CompareBank(r.Context(), principal(r), limit, offset)
	s.compared(w, r, 200, out, e)
}
