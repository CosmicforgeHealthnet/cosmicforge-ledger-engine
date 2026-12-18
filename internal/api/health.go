package api

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// Check is one dependency shown on the readiness page.
type Check struct {
	Name string
	// Required checks decide readiness. Others are only reported, so that a stopped
	// worker does not take a working API out of service: its jobs wait in the queue.
	Required bool
	Run      func(context.Context) error
}
type readiness struct {
	Status    string            `json:"status"`
	Checks    map[string]string `json:"checks"`
	Code      string            `json:"code,omitempty"`
	RequestID string            `json:"request_id,omitempty"`
}

// ready is public, so it says only "connected" or "down". Causes go to the log.
func (s Service) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	errs := make([]error, len(s.Checks))
	var wg sync.WaitGroup
	for i, c := range s.Checks {
		wg.Go(func() { errs[i] = c.Run(ctx) })
	}
	wg.Wait()
	out, status := readiness{Status: "ready", Checks: map[string]string{}}, 200
	for i, c := range s.Checks {
		out.Checks[c.Name] = "connected"
		if errs[i] == nil {
			continue
		}
		out.Checks[c.Name] = "down"
		s.logFailure(r, c.Name+"_down", errs[i])
		if c.Required {
			out.Status, out.Code, status = "not_ready", "not_ready", 503
			out.RequestID, _ = r.Context().Value(ridKey{}).(string)
		}
	}
	write(w, status, out)
}
