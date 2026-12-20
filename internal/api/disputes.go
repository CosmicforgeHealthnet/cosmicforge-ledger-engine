package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

var (
	disputeReasons = []string{"not_received", "not_as_described", "duplicate", "not_recognised"}
	evidenceKinds  = []string{"order", "delivery", "correspondence"}
	evidenceTypes  = []string{"application/pdf", "image/png", "image/jpeg"}
)

func (s Service) disputes(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "q", "stage", "from", "to")
	if !ok {
		return
	}
	out, total, e := s.Finance.Disputes(r.Context(), principal(r), store.DisputeFilter{Query: f.Query, State: r.URL.Query().Get("stage"), From: f.From, To: f.To, Limit: f.Limit, Offset: f.Offset})
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset})
}
func (s Service) disputed(w http.ResponseWriter, r *http.Request, status int, out store.Dispute, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrNotDisputable):
		fail(w, r, 409, "payment_not_disputable")
	case errors.Is(e, store.ErrAlreadyDisputed):
		fail(w, r, 409, "already_disputed")
	case errors.Is(e, store.ErrDisputeTooLarge):
		fail(w, r, 409, "dispute_exceeds_payment")
	case errors.Is(e, store.ErrDisputeMoved):
		fail(w, r, 409, "dispute_moved")
	case errors.Is(e, store.ErrDeadlinePassed):
		fail(w, r, 409, "deadline_passed")
	case errors.Is(e, store.ErrNoEvidence):
		fail(w, r, 409, "no_evidence")
	default:
		s.respondErr(w, r, e)
	}
}
func (s Service) dispute(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Dispute(r.Context(), principal(r), id)
		s.disputed(w, r, 200, out, e)
	}
}
func (s Service) openDispute(w http.ResponseWriter, r *http.Request) {
	var in store.NewDispute
	if !decode(w, r, &in) {
		return
	}
	if !financial.ValidID(in.PaymentID) || in.Amount < 1 || in.Amount > financial.MaxAmountMinor || !slices.Contains(disputeReasons, in.Reason) {
		fail(w, r, 422, "invalid_dispute")
		return
	}
	out, e := s.Finance.OpenDispute(r.Context(), principal(r), in)
	s.disputed(w, r, 201, out, e)
}

// plainText accepts letters of any language, but no hidden characters.
func plainText(v string, longest int, allowed string) bool {
	return v != "" && utf8.ValidString(v) && utf8.RuneCountInString(v) <= longest &&
		!strings.ContainsFunc(v, func(c rune) bool {
			return (unicode.IsControl(c) || unicode.Is(unicode.Cf, c)) && !strings.ContainsRune(allowed, c)
		})
}
func (s Service) disputeStatement(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		Statement string `json:"statement"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	in.Statement = strings.TrimSpace(strings.ReplaceAll(in.Statement, "\r\n", "\n"))
	if !plainText(in.Statement, 2000, "\n\t") {
		fail(w, r, 422, "invalid_statement")
		return
	}
	out, e := s.Finance.WriteStatement(r.Context(), principal(r), id, in.Statement)
	s.disputed(w, r, 200, out, e)
}
func evidence(w http.ResponseWriter, r *http.Request) (id, kind string, ok bool) {
	if id, ok = pathID(w, r); !ok {
		return
	}
	if kind = r.PathValue("kind"); !slices.Contains(evidenceKinds, kind) {
		fail(w, r, 404, "not_found")
		return "", "", false
	}
	return id, kind, true
}

// addEvidence takes the file itself as the body, and its name in the address. The content must be what the type says.
func (s Service) addEvidence(w http.ResponseWriter, r *http.Request) {
	id, kind, ok := evidence(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	given, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || !slices.Contains(evidenceTypes, given) || !plainText(name, 100, "") || strings.ContainsAny(name, `/\`) {
		fail(w, r, 422, "invalid_file")
		return
	}
	content, e := io.ReadAll(r.Body)
	if e != nil {
		var max *http.MaxBytesError
		if errors.As(e, &max) {
			fail(w, r, 413, "file_too_large")
		} else {
			fail(w, r, 400, "invalid_file")
		}
		return
	}
	if http.DetectContentType(content) != given {
		fail(w, r, 422, "invalid_file")
		return
	}
	out, e := s.Finance.AddEvidence(r.Context(), principal(r), id, store.DisputeFile{Kind: kind, Name: name, Type: given, Content: content})
	s.disputed(w, r, 200, out, e)
}

// evidenceFile always gives a download, so that a browser never opens the file as a page of this address.
func (s Service) evidenceFile(w http.ResponseWriter, r *http.Request) {
	id, kind, ok := evidence(w, r)
	if !ok {
		return
	}
	file, e := s.Finance.Evidence(r.Context(), principal(r), id, kind)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	w.Header().Set("Content-Type", file.Type)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
	w.Header().Set("Content-Length", strconv.Itoa(len(file.Content)))
	_, _ = w.Write(file.Content)
}
func (s Service) submitDispute(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok && decode(w, r, &struct{}{}) {
		out, e := s.Finance.SubmitDispute(r.Context(), principal(r), id)
		s.disputed(w, r, 200, out, e)
	}
}

// acceptDispute gives money away, so it needs a recent code.
func (s Service) acceptDispute(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok && decode(w, r, &struct{}{}) && verified(w, r) {
		out, e := s.Finance.AcceptDispute(r.Context(), principal(r), id)
		s.disputed(w, r, 200, out, e)
	}
}
func (s Service) decideDispute(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		Outcome string `json:"outcome"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if !store.ValidOutcome(in.Outcome) {
		fail(w, r, 422, "invalid_outcome")
		return
	}
	out, e := s.Finance.DecideDispute(r.Context(), principal(r), id, in.Outcome)
	s.disputed(w, r, 200, out, e)
}
