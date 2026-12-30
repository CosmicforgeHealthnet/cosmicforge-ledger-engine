package api

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// messagesPerNetwork leaves room for a busy provider, which sends everything from a few addresses.
const messagesPerNetwork = 3000

// providerMessage takes what a provider tells us. Its signature is the only credential. It is answered once the message is saved;
// what follows from it happens afterwards, and never on the message's word alone.
func (s Service) providerMessage(w http.ResponseWriter, r *http.Request) {
	if !s.allowedAt(w, r, "provider-message:"+client(r), messagesPerNetwork, time.Minute) {
		return
	}
	body, e := io.ReadAll(r.Body)
	if e != nil {
		fail(w, r, 413, "body_too_large")
		return
	}
	news, e := s.Finance.ReceiveMessage(r.Context(), r.PathValue("provider"), r.Header, body)
	switch {
	case errors.Is(e, provider.ErrSignature):
		s.logFailure(r, "provider_message_refused", errors.New("signature"))
		fail(w, r, 401, "invalid_signature")
	case errors.Is(e, provider.ErrMessage):
		s.logFailure(r, "provider_message_refused", errors.New("not readable"))
		fail(w, r, 422, "invalid_request")
	case e != nil:
		s.respondErr(w, r, e)
	default:
		write(w, 200, map[string]bool{"received": true, "duplicate": !news})
	}
}

func (s Service) staffMessages(w http.ResponseWriter, r *http.Request, session string) {
	state := r.URL.Query().Get("state")
	if state != "" && state != "received" && state != "done" && state != "set_aside" {
		s.respondErr(w, r, store.ErrInvalid)
		return
	}
	out, e := s.Accounts.StaffMessages(r.Context(), session, state)
	s.staffAnswer(w, r, 200, map[string]any{"items": out}, e)
}
