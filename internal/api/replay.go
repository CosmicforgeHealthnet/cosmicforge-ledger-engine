package api

import (
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// replayWebhooks sends events once more to one endpoint of the shop. Limited, because one request can send hundreds.
func (s Service) replayWebhooks(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in store.WebhookReplay
	if !ok || !decode(w, r, &in) {
		return
	}
	if e := in.Validate(); e != nil {
		s.respondErr(w, r, e)
		return
	}
	if !s.allowedAt(w, r, "webhook-replay:"+principal(r).TenantID, 10, time.Hour) {
		return
	}
	n, e := s.Finance.ReplayWebhooks(r.Context(), principal(r), id, in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 202, map[string]int{"deliveries": n})
}

func (s Service) staffRecordEvents(w http.ResponseWriter, r *http.Request, session string) {
	if shop, id, ok := casePath(w, r); ok {
		out, e := s.Accounts.StaffRecordEvents(r.Context(), session, shop, id)
		s.staffAnswer(w, r, 200, map[string]any{"items": out}, e)
	}
}
func (s Service) staffReplay(w http.ResponseWriter, r *http.Request, session string) {
	shop, _, ok := casePath(w, r)
	if !ok {
		return
	}
	if id, reason, ok := staffReason(w, r); ok {
		n, e := s.Accounts.StaffReplay(r.Context(), session, shop, id, reason)
		s.staffAnswer(w, r, 202, map[string]int{"events": n}, e)
	}
}
func (s Service) staffRetryMessage(w http.ResponseWriter, r *http.Request, session string) {
	if id, reason, ok := staffReason(w, r); ok {
		s.staffAnswer(w, r, 202, map[string]string{"status": "received"}, s.Accounts.StaffRetryMessage(r.Context(), session, id, reason))
	}
}
