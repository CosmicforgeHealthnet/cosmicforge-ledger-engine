package api

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

var (
	recipientReference = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	recipientSubject   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`) // as for the people of an app
)

// Account checks and additions are limited per shop, so that nobody can walk through account numbers.
const (
	resolvesPerMinute = 60
	recipientsPerHour = 300
)

// stepDone asks a person for the second step. A shop's server holds its secret key instead.
func stepDone(w http.ResponseWriter, r *http.Request) bool {
	return principal(r).Role == identity.KeyRole || verified(w, r)
}

func (s Service) bankList(w http.ResponseWriter, r *http.Request) {
	write(w, 200, map[string]any{"items": banks.List})
}

// account reads a bank code and a whole account number, and checks them with the sandbox bank.
func (s Service) account(w http.ResponseWriter, r *http.Request, code, number string) (banks.Bank, string, bool) {
	bank, ok := banks.Find(code)
	if !ok {
		fail(w, r, 422, "invalid_bank_code")
		return bank, "", false
	}
	if !banks.ValidNumber(number) {
		fail(w, r, 422, "invalid_account_number")
		return bank, "", false
	}
	if !s.allowedAt(w, r, "bank-resolve:"+principal(r).TenantID, resolvesPerMinute, time.Minute) {
		return bank, "", false
	}
	holder, e := s.Finance.AccountHolder(r.Context(), bank, number)
	switch {
	case errors.Is(e, banks.ErrNotFound):
		fail(w, r, 422, "account_not_found")
	case errors.Is(e, banks.ErrUnavailable):
		w.Header().Set("Retry-After", "30")
		fail(w, r, 503, "bank_unavailable")
	case e != nil:
		s.respondErr(w, r, e)
	}
	return bank, holder, e == nil
}

// resolveAccount gives the name on an account. The number is not kept.
func (s Service) resolveAccount(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code   string `json:"bank_code"`
		Number string `json:"account_number"`
	}
	if !decode(w, r, &in) {
		return
	}
	bank, holder, ok := s.account(w, r, in.Code, in.Number)
	if !ok {
		return
	}
	write(w, 200, map[string]string{"bank_code": bank.Code, "bank": bank.Name, "account_name": holder, "last4": in.Number[6:]})
}

func (s Service) recipientAnswer(w http.ResponseWriter, r *http.Request, status int, out store.Recipient, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrReferenceInUse):
		fail(w, r, 409, "recipient_reference_in_use")
	case errors.Is(e, store.ErrTooManyRecipients):
		fail(w, r, 409, "too_many_recipients")
	default:
		s.respondErr(w, r, e)
	}
}

// createRecipient checks the account first, and keeps the name it found and the last four digits.
func (s Service) createRecipient(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code       string `json:"bank_code"`
		Number     string `json:"account_number"`
		Reference  string `json:"reference"`
		SubjectRef string `json:"subject_ref"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Reference != "" && !recipientReference.MatchString(in.Reference) {
		fail(w, r, 422, "invalid_reference")
		return
	}
	if in.SubjectRef != "" && !recipientSubject.MatchString(in.SubjectRef) {
		fail(w, r, 422, "invalid_subject_ref")
		return
	}
	if !stepDone(w, r) || !s.allowedAt(w, r, "recipients:"+principal(r).TenantID, recipientsPerHour, time.Hour) {
		return
	}
	bank, holder, ok := s.account(w, r, in.Code, in.Number)
	if !ok {
		return
	}
	out, existed, e := s.Finance.CreateRecipient(r.Context(), principal(r), store.NewRecipient{Bank: bank, Holder: holder, Last4: in.Number[6:], Reference: in.Reference, SubjectRef: in.SubjectRef})
	status := 201
	if existed {
		status = 200
	}
	s.recipientAnswer(w, r, status, out, e)
}

func (s Service) recipients(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := store.RecipientFilter{Limit: 50}
	for name, v := range q {
		ok := len(v) == 1
		switch {
		case !ok:
		case name == "reference":
			ok, in.Reference = recipientReference.MatchString(v[0]), v[0]
		case name == "subject_ref":
			ok, in.SubjectRef = recipientSubject.MatchString(v[0]), v[0]
		case name == "state":
			ok, in.State = v[0] == "active" || v[0] == "disabled", v[0]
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
	out, total, e := s.Finance.Recipients(r.Context(), principal(r), in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total, "limit": in.Limit, "offset": in.Offset})
}
func (s Service) recipient(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.GetRecipient(r.Context(), principal(r), id)
	s.recipientAnswer(w, r, 200, out, e)
}
func (s Service) disableRecipient(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !stepDone(w, r) {
		return
	}
	out, e := s.Finance.DisableRecipient(r.Context(), principal(r), id)
	s.recipientAnswer(w, r, 200, out, e)
}
