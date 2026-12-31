package api

import (
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// payoutsPerHour limits how many payouts a shop can ask for. Each still waits for a person.
const payoutsPerHour = 300

// createPayout asks to pay a recipient. A shop's server may ask with its secret key; a person approves it.
func (s Service) createPayout(w http.ResponseWriter, r *http.Request) {
	k := r.Header.Values("Idempotency-Key")
	if len(k) != 1 || !financial.ValidKey(k[0]) {
		fail(w, r, 400, "invalid_idempotency_key")
		return
	}
	var in struct {
		AmountMinor int64      `json:"amount_minor"`
		Currency    string     `json:"currency"`
		RecipientID string     `json:"recipient_id"`
		Reference   string     `json:"reference"`
		Reason      string     `json:"reason"`
		FromShares  bool       `json:"from_shares"`
		ExpiresAt   *time.Time `json:"expires_at"`
		MandateID   string     `json:"mandate_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	intent := financial.CreateIntent{Kind: "transfer", AmountMinor: in.AmountMinor, Currency: in.Currency, RecipientID: in.RecipientID, Reference: in.Reference, Reason: in.Reason, FromShares: in.FromShares, ExpiresAt: in.ExpiresAt, MandateID: in.MandateID}
	if in.MandateID == "" && !principal(r).Allows("create") {
		fail(w, r, 403, "forbidden")
		return
	}
	if in.RecipientID == "" || intent.Validate() != nil {
		fail(w, r, 422, "invalid_payout")
		return
	}
	if !stepDone(w, r) || !s.allowedAt(w, r, "payouts:"+principal(r).TenantID, payoutsPerHour, time.Hour) {
		return
	}
	out, replay, e := s.Finance.Create(r.Context(), principal(r), intent, k[0])
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
		write(w, 200, out)
		return
	}
	write(w, 201, out)
}

func (s Service) payouts(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "q", "state", "recipient", "from", "to", "min", "max")
	if !ok {
		return
	}
	f.Kind, f.Payouts = "transfer", true
	out, total, e := s.Finance.List(r.Context(), principal(r), f)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset})
}

func (s Service) payout(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.Get(r.Context(), principal(r), id)
	if e == nil && out.Recipient == nil { // a payment, refund or plain transfer is not a payout
		e = store.ErrNotFound
	}
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
