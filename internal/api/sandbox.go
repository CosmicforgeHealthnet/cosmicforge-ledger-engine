package api

import (
	"net/http"
	"time"

	apispec "github.com/cosmicforge-fintech/cufs/api"
)

// scenarios lists the fixed sandbox tests, with the last run of each.
func (s Service) scenarios(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.ListScenarios(r.Context(), principal(r))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out})
}

// runScenario runs one. Limited, as each run makes test records and may send webhooks.
func (s Service) runScenario(w http.ResponseWriter, r *http.Request) {
	if !decode(w, r, &struct{}{}) || !s.allowedAt(w, r, "scenario:"+principal(r).TenantID, 30, time.Hour) {
		return
	}
	out, e := s.Finance.RunScenario(r.Context(), principal(r), r.PathValue("scenario"))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 201, out)
}

// openAPI serves the API description to anyone: it holds no secrets, and the code it describes is public.
func openAPI(w http.ResponseWriter, r *http.Request) {
	data, e := apispec.JSON()
	if e != nil {
		fail(w, r, 500, "internal_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(data)
}
