package api

import (
	"errors"
	"net/http"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

func (s Service) signalAnswer(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	switch {
	case errors.Is(e, store.ErrInvalid):
		fail(w, r, 422, "invalid_signal")
	case errors.Is(e, store.ErrTooManySignals):
		fail(w, r, 429, "too_many_signals")
	default:
		s.books(w, r, status, out, e)
	}
}
func (s Service) signalKinds(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.SignalKinds(r.Context(), principal(r))
	s.signalAnswer(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) signals(w http.ResponseWriter, r *http.Request) {
	if f, ok := filters(w, r, "limit", "offset", "person"); ok {
		out, total, e := s.Finance.Signals(r.Context(), principal(r), r.URL.Query().Get("person"), f.Limit, f.Offset)
		s.signalAnswer(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
	}
}

// reportSignal takes a signed fraud signal of an app. The app hears that we have it, never whether somebody else said the same.
func (s Service) reportSignal(w http.ResponseWriter, r *http.Request) {
	var in financial.Signal
	body, signature, _, ok := s.signedBody(w, r, &in)
	if !ok {
		return
	}
	out, replay, e := s.Finance.ReportSignal(r.Context(), principal(r), in, body, signature)
	status := 201
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.signalAnswer(w, r, status, out, e)
}
func (s Service) withdrawSignal(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in financial.SignalEnd
	body, signature, _, ok := s.signedBody(w, r, &in)
	if !ok {
		return
	}
	if in.ID != id {
		fail(w, r, 422, "invalid_signal")
		return
	}
	out, e := s.Finance.WithdrawSignal(r.Context(), principal(r), in, body, signature)
	s.signalAnswer(w, r, 200, out, e)
}

func (s Service) staffSignals(w http.ResponseWriter, r *http.Request, session string) {
	if f, ok := filters(w, r, "limit", "offset", "person", "signal_state"); ok {
		q := r.URL.Query()
		out, total, e := s.Accounts.StaffSignals(r.Context(), session, q.Get("signal_state"), q.Get("person"), f.Limit, f.Offset)
		s.staffAnswer(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
	}
}
func (s Service) staffSignalAct(w http.ResponseWriter, r *http.Request, session string) {
	if id, reason, ok := staffReason(w, r); ok {
		s.staffAnswer(w, r, 200, map[string]string{"status": "done"}, s.Accounts.StaffSignalAct(r.Context(), session, id, r.PathValue("action"), reason))
	}
}
