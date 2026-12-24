package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// chargesPerHour limits how often a shop charges saved cards.
const chargesPerHour = 600

func (s Service) cardAnswer(w http.ResponseWriter, r *http.Request, status int, out any, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrCardRemoved):
		fail(w, r, 409, "card_removed")
	case errors.Is(e, store.ErrCardExpired):
		fail(w, r, 409, "card_expired")
	default:
		s.respondErr(w, r, e)
	}
}

func (s Service) savedCards(w http.ResponseWriter, r *http.Request) {
	in := store.CardFilter{Limit: 50}
	for name, v := range r.URL.Query() {
		ok := len(v) == 1
		switch {
		case !ok:
		case name == "customer":
			ok, in.Customer = financial.ValidID(v[0]), v[0]
		case name == "state":
			ok, in.State = v[0] == "active" || v[0] == "removed", v[0]
		case name == "limit" || name == "offset":
			if ok = listRules[name](v[0]); ok {
				n, _ := strconv.Atoi(v[0])
				if name == "limit" {
					in.Limit = n
				} else {
					in.Offset = n
				}
			}
		default:
			ok = false
		}
		if !ok {
			code := "invalid_filter"
			if name == "limit" || name == "offset" {
				code = "invalid_pagination"
			}
			fail(w, r, 400, code)
			return
		}
	}
	out, total, e := s.Finance.SavedCards(r.Context(), principal(r), in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": in.Limit, "offset": in.Offset})
}
func (s Service) savedCard(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.GetSavedCard(r.Context(), principal(r), id)
	s.cardAnswer(w, r, 200, out, e)
}
func (s Service) removeSavedCard(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !stepDone(w, r) {
		return
	}
	out, e := s.Finance.RemoveSavedCard(r.Context(), principal(r), id)
	s.cardAnswer(w, r, 200, out, e)
}

// chargeSavedCard takes a payment from a saved card now. The answer is final: succeeded or failed.
func (s Service) chargeSavedCard(w http.ResponseWriter, r *http.Request) {
	k := r.Header.Values("Idempotency-Key")
	if len(k) != 1 || !financial.ValidKey(k[0]) {
		fail(w, r, 400, "invalid_idempotency_key")
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in store.Charge
	if !decode(w, r, &in) {
		return
	}
	if in.Currency == "" {
		in.Currency = "NGN"
	}
	if (financial.CreateIntent{Kind: "payment", AmountMinor: in.AmountMinor, Currency: in.Currency, Reference: in.Reference, ApplicationID: in.ApplicationID}).Validate() != nil {
		fail(w, r, 422, "invalid_charge")
		return
	}
	if p := principal(r); p.Role == identity.KeyRole && !keysApp(p, &in.ApplicationID) {
		fail(w, r, 403, "forbidden")
		return
	}
	if !stepDone(w, r) || !s.allowedAt(w, r, "card-charges:"+principal(r).TenantID, chargesPerHour, time.Hour) {
		return
	}
	out, replay, e := s.Finance.ChargeSavedCard(r.Context(), principal(r), id, in, k[0])
	status := 201
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
		status = 200
	}
	s.cardAnswer(w, r, status, out, e)
}
