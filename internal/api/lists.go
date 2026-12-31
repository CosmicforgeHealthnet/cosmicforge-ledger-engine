package api

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// listRules say which values a list accepts for each name in the address. Any other name is refused.
func oneOf(values ...string) func(string) bool {
	return func(v string) bool { return slices.Contains(values, v) }
}
func between(low, high int64) func(string) bool {
	return func(v string) bool {
		n, e := strconv.ParseInt(v, 10, 64)
		return e == nil && n >= low && n <= high
	}
}
func day(v string) bool { _, e := time.Parse(time.DateOnly, v); return e == nil && v >= "2000" }
func text(v string) bool {
	return utf8.ValidString(v) && len(v) <= 100 && !strings.Contains(v, "\x00")
}

var listRules = map[string]func(string) bool{
	"limit": between(1, 100), "offset": between(0, 10000), "q": text,
	"kind":    oneOf("payment", "refund", "transfer"),
	"state":   oneOf("created", "approval_pending", "approved", "rejected", "processing", "succeeded", "failed", "sandbox_confirmed", "sandbox_failed"),
	"status":  oneOf("draft", "ready", "processing", "paid", "failed", "reconciled"),
	"stage":   oneOf("evidence_required", "submitted", "under_review", "won", "lost", "withdrawn"),
	"channel": financial.ValidChannel, "application": financial.ValidID, "customer": financial.ValidID,
	"size": oneOf("full", "partial"), "from": day, "to": day,
	"delivery": oneOf("pending", "retrying", "delivered", "failed"), "endpoint": financial.ValidID,
	"entry":    oneOf("payment", "fee", "refund", "transfer", "settlement", "dispute", "split", "move", "reversal", "account_transfer", "account_funding"),
	"progress": oneOf("approval_pending", "rejected", "running", "undoing", "succeeded", "undone", "needs_attention"),
	"batch":    oneOf("approval_pending", "rejected", "approved", "finished", "cancelled"),
	"staff":    financial.ValidID, "about": financial.ValidID, "merchant": financial.ValidID,
	"handled": oneOf("received", "applied", "outdated", "conflict"), "payment": financial.ValidID,
	"person": financial.ValidID, "signal_state": oneOf("active", "ended", "withdrawn", "dismissed"),
	"lent":          oneOf("waiting", "active", "ended", "revoked"),
	"decision":      oneOf("approval_pending", "approved", "rejected"),
	"type":          oneOf(financial.AccountTypes...),
	"account_state": oneOf("approval_pending", "active", "frozen", "closed", "rejected"),
	"move_state":    oneOf("approval_pending", "succeeded", "rejected"),
	"currency":      func(v string) bool { return len(v) == 3 && strings.ToUpper(v) == v }, "account": financial.ValidID,
	"recipient": financial.ValidID, "reference": text, "min": between(1, financial.MaxAmountMinor), "max": between(1, financial.MaxAmountMinor),
}

// filters reads the accepted names from the address, or answers 400.
func filters(w http.ResponseWriter, r *http.Request, accepted ...string) (store.IntentFilter, bool) {
	number := func(v string, otherwise int64) int64 {
		if n, e := strconv.ParseInt(v, 10, 64); e == nil {
			return n
		}
		return otherwise
	}
	values := r.URL.Query()
	for name, v := range values {
		if len(v) != 1 || !slices.Contains(accepted, name) || !listRules[name](v[0]) {
			code := "invalid_filter"
			if name == "limit" || name == "offset" || len(accepted) == 2 {
				code = "invalid_pagination"
			}
			fail(w, r, 400, code)
			return store.IntentFilter{}, false
		}
	}
	return store.IntentFilter{Kind: values.Get("kind"), State: values.Get("state"), Channel: values.Get("channel"), Application: values.Get("application"),
		Customer: values.Get("customer"), Recipient: values.Get("recipient"), Reference: strings.TrimSpace(values.Get("reference")), Query: strings.TrimSpace(values.Get("q")), Size: values.Get("size"), From: values.Get("from"), To: values.Get("to"),
		Min: number(values.Get("min"), 0), Max: number(values.Get("max"), 0),
		Limit: int(number(values.Get("limit"), 50)), Offset: int(number(values.Get("offset"), 0))}, true
}
func (s Service) list(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "q", "kind", "state", "channel", "application", "customer", "size", "from", "to", "min", "max")
	if !ok {
		return
	}
	out, total, e := s.Finance.List(r.Context(), principal(r), f)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset})
}

// summary gives the figures of a period of at most a year.
func (s Service) summary(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "from", "to", "application")
	if !ok {
		return
	}
	from, e1 := time.Parse(time.DateOnly, f.From)
	to, e2 := time.Parse(time.DateOnly, f.To)
	if e1 != nil || e2 != nil || to.Before(from) || to.Sub(from) > 366*24*time.Hour {
		fail(w, r, 400, "invalid_filter")
		return
	}
	out, e := s.Finance.Summary(r.Context(), principal(r), f)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) failPayment(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.FailSandbox(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) registryList(k string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, ok := filters(w, r, "limit", "offset", "q")
		if !ok {
			return
		}
		out, total, e := s.Finance.RegistryList(r.Context(), principal(r), k, f.Query, f.Limit, f.Offset)
		if e != nil {
			s.respondErr(w, r, e)
			return
		}
		write(w, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset})
	}
}

// page reads only limit and offset.
func page(w http.ResponseWriter, r *http.Request) (int, int, bool) {
	f, ok := filters(w, r, "limit", "offset")
	return f.Limit, f.Offset, ok
}
