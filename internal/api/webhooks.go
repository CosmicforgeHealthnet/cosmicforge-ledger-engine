package api

import (
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
)

// withSecret answers with an endpoint and, this once, its signing secret.
func (s Service) withSecret(w http.ResponseWriter, status int, ep store.Endpoint) {
	write(w, status, map[string]any{"endpoint": ep, "secret": s.Accounts.Steps.WebhookSecret(ep.ID, ep.Nonce)})
}

func (s Service) webhookEvents(w http.ResponseWriter, r *http.Request) {
	type event struct {
		Type  string `json:"type"`
		About string `json:"description"`
	}
	out := make([]event, len(webhook.Events))
	for i, e := range webhook.Events {
		out[i] = event{e.Type, e.About}
	}
	write(w, 200, map[string]any{"items": out, "signature_header": "CosmicForge-Signature", "tolerance_seconds": int(webhook.Tolerance.Seconds())})
}
func (s Service) listEndpoints(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Endpoints(r.Context(), principal(r))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "max_endpoints": store.MaxEndpoints})
}
func (s Service) getEndpoint(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	ep, e := s.Finance.Endpoint(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, ep)
}

// createEndpoint needs a recent second step: whoever chooses the address hears about every payment.
func (s Service) createEndpoint(w http.ResponseWriter, r *http.Request) {
	var in store.EndpointInput
	if !decode(w, r, &in) || !verified(w, r) {
		return
	}
	ep, e := s.Finance.CreateEndpoint(r.Context(), principal(r), in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	s.withSecret(w, 201, ep)
}

// updateEndpoint changes an endpoint. A new address needs a recent second step, as a new endpoint does.
func (s Service) updateEndpoint(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in store.EndpointInput
	if !ok || !decode(w, r, &in) || (in.URL != nil && !verified(w, r)) {
		return
	}
	ep, e := s.Finance.UpdateEndpoint(r.Context(), principal(r), id, in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, ep)
}
func (s Service) rotateEndpointSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		Now bool `json:"expire_now"`
	}
	if !ok || !decode(w, r, &in) || !verified(w, r) {
		return
	}
	ep, e := s.Finance.RotateEndpointSecret(r.Context(), principal(r), id, in.Now)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	s.withSecret(w, 200, ep)
}

// testEndpoint sends a test event. Limited, so it cannot be used to make this server knock on doors.
func (s Service) testEndpoint(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !s.allowedAt(w, r, "webhook-test:"+principal(r).TenantID, 10, time.Hour) {
		return
	}
	delivery, e := s.Finance.SendTestEvent(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 202, map[string]any{"delivery_id": delivery})
}

// deliveries lists webhook deliveries: newest first, by state, endpoint, day or an event, resource or delivery ID.
func (s Service) deliveries(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "q", "delivery", "endpoint", "from", "to")
	if !ok {
		return
	}
	in := store.DeliveryFilter{State: r.URL.Query().Get("delivery"), Endpoint: r.URL.Query().Get("endpoint"), Query: f.Query, From: f.From, To: f.To, Limit: f.Limit, Offset: f.Offset}
	out, total, e := s.Finance.Deliveries(r.Context(), principal(r), in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": in.Limit, "offset": in.Offset})
}
func (s Service) delivery(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.Delivery(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}

// retryDelivery sends a finished delivery again. Limited like test events: it only knocks on the shop's own door.
func (s Service) retryDelivery(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !s.allowedAt(w, r, "webhook-retry:"+principal(r).TenantID, 30, time.Hour) {
		return
	}
	out, e := s.Finance.RetryDelivery(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 202, out)
}
