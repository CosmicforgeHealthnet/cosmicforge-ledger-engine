package api

import (
	"encoding/csv"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// books answers with the result, or with the code of an error that only the ledger has.
func (s Service) books(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrNotSplittable):
		fail(w, r, 409, "payment_not_splittable")
	case errors.Is(e, store.ErrSharesExceedPayment):
		fail(w, r, 409, "shares_exceed_payment")
	case errors.Is(e, store.ErrUseRefund):
		fail(w, r, 409, "use_a_refund")
	case errors.Is(e, store.ErrNotReversible):
		fail(w, r, 409, "not_reversible")
	case errors.Is(e, store.ErrAlreadyReversed):
		fail(w, r, 409, "already_reversed")
	case errors.Is(e, store.ErrCannotClose):
		fail(w, r, 409, "cannot_close")
	case errors.Is(e, store.ErrTooManyEntries):
		fail(w, r, 422, "too_many_entries")
	default:
		s.respondErr(w, r, e)
	}
}

// idempotencyKey reads the header that makes a request safe to repeat.
func idempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	k := r.Header.Values("Idempotency-Key")
	if len(k) != 1 || !financial.ValidKey(k[0]) {
		fail(w, r, 400, "invalid_idempotency_key")
		return "", false
	}
	return k[0], true
}

// firstOrAgain is 201 for something new, and 200 when a repeated request gives the first answer again.
func firstOrAgain(w http.ResponseWriter, replay bool) int {
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
		return 200
	}
	return 201
}

// splitPayment shares out a confirmed payment. A shop's server may ask with its secret key.
func (s Service) splitPayment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r)
	var in struct {
		Shares []financial.Share `json:"shares"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if _, e := financial.CheckShares(in.Shares); e != nil {
		fail(w, r, 422, "invalid_shares")
		return
	}
	if !stepDone(w, r) {
		return
	}
	out, replay, e := s.Finance.SplitPayment(r.Context(), principal(r), id, in.Shares, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}
func (s Service) paymentSplits(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Splits(r.Context(), principal(r), id)
		s.books(w, r, 200, map[string]any{"items": out}, e)
	}
}
func (s Service) receiverBalance(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.ReceiverBalance(r.Context(), principal(r), id)
		s.books(w, r, 200, out, e)
	}
}
func (s Service) ledgerAccounts(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.LedgerAccounts(r.Context(), principal(r))
	s.books(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) ledgerEntries(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "from", "to", "entry")
	if !ok {
		return
	}
	out, total, e := s.Finance.LedgerEntries(r.Context(), principal(r), store.LedgerFilter{From: f.From, To: f.To, Kind: r.URL.Query().Get("entry"), Limit: f.Limit, Offset: f.Offset})
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}

// exportLedger gives the lines of at most a year as a file for a spreadsheet. Every value is a number, a date, or a
// word or record number of ours, so none can start a formula.
func (s Service) exportLedger(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "from", "to")
	if !ok {
		return
	}
	from, e1 := time.Parse(time.DateOnly, f.From)
	to, e2 := time.Parse(time.DateOnly, f.To)
	if e1 != nil || e2 != nil || to.Before(from) || to.Sub(from) > 366*24*time.Hour {
		fail(w, r, 400, "invalid_filter")
		return
	}
	lines, e := s.Finance.ExportLedger(r.Context(), principal(r), f.From, f.To)
	if e != nil {
		s.books(w, r, 0, nil, e)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="ledger-`+f.From+`-to-`+f.To+`.csv"`)
	out := csv.NewWriter(w)
	_ = out.Write([]string{"time", "entry_id", "kind", "account", "account_id", "recipient_id", "debit_minor", "credit_minor", "currency", "source_id", "reverses"})
	for _, l := range lines {
		debit, credit := strconv.FormatInt(l.Amount, 10), ""
		if l.Side == "credit" {
			debit, credit = credit, debit
		}
		_ = out.Write([]string{l.At.UTC().Format(time.RFC3339), l.Entry, l.Kind, l.Code, l.AccountIdent, l.Receiver, debit, credit, l.Currency, l.Source, l.Reverses})
	}
	out.Flush()
}
func (s Service) ledgerPeriods(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := page(w, r)
	if !ok {
		return
	}
	out, total, e := s.Finance.LedgerPeriods(r.Context(), principal(r), limit, offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": limit, "offset": offset}, e)
}

// closePeriod cannot be undone, so it needs a recent code.
func (s Service) closePeriod(w http.ResponseWriter, r *http.Request) {
	var in struct {
		To string `json:"to"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !day(in.To) {
		fail(w, r, 422, "invalid_day")
		return
	}
	if !verified(w, r) {
		return
	}
	out, e := s.Finance.ClosePeriod(r.Context(), principal(r), in.To)
	s.books(w, r, 201, out, e)
}
func (s Service) ledgerRequests(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "decision")
	if !ok {
		return
	}
	out, total, e := s.Finance.LedgerRequests(r.Context(), principal(r), r.URL.Query().Get("decision"), f.Limit, f.Offset)
	s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}

// requestLedgerChange is open to everybody who can read; the store says who may ask for what.
func (s Service) requestLedgerChange(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.LedgerRequest
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Validate() != nil {
		fail(w, r, 422, "invalid_ledger_request")
		return
	}
	if !stepDone(w, r) {
		return
	}
	out, replay, e := s.Finance.RequestLedgerChange(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.books(w, r, status, out, e)
}
func (s Service) decideLedgerChange(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideLedgerChange(r.Context(), principal(r), id, decision, reason)
		s.compared(w, r, 200, out, e)
	}
}
