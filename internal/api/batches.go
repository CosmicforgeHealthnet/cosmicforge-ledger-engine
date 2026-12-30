package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// batchesPerHour limits how many batches a shop can ask for. Each still waits for a person.
const batchesPerHour = 30

// withItem makes fail say which payout is the problem.
type withItem struct {
	http.ResponseWriter
	item int
}

// batched answers like books, and says which payout of a batch is the problem.
func (s Service) batched(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	var item store.ItemError
	if errors.As(e, &item) && item.Item > 0 {
		w = withItem{w, item.Item}
	}
	switch {
	case errors.Is(e, store.ErrSendAt):
		fail(w, r, 422, "invalid_send_at")
	case errors.Is(e, store.ErrInvalid):
		fail(w, r, 422, "invalid_batch")
	default:
		s.books(w, r, status, out, e)
	}
}

// createPayoutBatch asks for payouts that are approved together. A shop's server may ask with its secret key.
func (s Service) createPayoutBatch(w http.ResponseWriter, r *http.Request) {
	key, ok := idempotencyKey(w, r)
	var in financial.NewBatch
	if !ok || !decode(w, r, &in) {
		return
	}
	if item, e := in.Validate(); e != nil {
		s.batched(w, r, 0, nil, store.ItemError{Item: item, Err: store.ErrInvalid})
		return
	}
	if !stepDone(w, r) || !s.allowedAt(w, r, "batches:"+principal(r).TenantID, batchesPerHour, time.Hour) {
		return
	}
	out, replay, e := s.Finance.CreateBatch(r.Context(), principal(r), in, key)
	status := 0
	if e == nil {
		status = firstOrAgain(w, replay)
	}
	s.batched(w, r, status, out, e)
}
func (s Service) payoutBatches(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "batch")
	if !ok {
		return
	}
	out, total, e := s.Finance.Batches(r.Context(), principal(r), r.URL.Query().Get("batch"), f.Limit, f.Offset)
	s.batched(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
}
func (s Service) payoutBatch(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Batch(r.Context(), principal(r), id)
		s.batched(w, r, 200, out, e)
	}
}
func (s Service) decidePayoutBatch(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideBatch(r.Context(), principal(r), id, decision, reason)
		s.batched(w, r, 200, out, e)
	}
}

// cancelPayoutBatch stops what was not sent yet. The store decides who may do it.
func (s Service) cancelPayoutBatch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	reason, ok := s.reason(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.CancelBatch(r.Context(), principal(r), id, reason)
	s.batched(w, r, 200, out, e)
}
