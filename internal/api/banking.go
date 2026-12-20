package api

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cosmicforge-fintech/cufs/internal/store"
)

var (
	accountNumber = regexp.MustCompile(`^[0-9]{10}$`)
	// manyDigits finds an account number that was typed into the wrong box. Those must not be stored.
	manyDigits = regexp.MustCompile(`[0-9]([ .-]?[0-9]){4}`)
)

// label tidies the name of a bank or account holder, and says whether it can be one.
func label(v string, most int) (string, bool) {
	v = strings.Join(strings.Fields(v), " ")
	n := utf8.RuneCountInString(v)
	return v, utf8.ValidString(v) && n >= 2 && n <= most && !manyDigits.MatchString(v) && strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}
func (s Service) banking(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.Banking(r.Context(), principal(r))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, out)
}
func (s Service) bankAnswer(w http.ResponseWriter, r *http.Request, status int, out store.BankRequest, e error) {
	switch {
	case e == nil:
		write(w, status, out)
	case errors.Is(e, store.ErrBankAccountExists):
		fail(w, r, 409, "bank_account_exists")
	case errors.Is(e, store.ErrTooManyBankAccounts):
		fail(w, r, 409, "too_many_bank_accounts")
	case errors.Is(e, store.ErrBankRequestOpen):
		fail(w, r, 409, "bank_request_open")
	default:
		s.respondErr(w, r, e)
	}
}

// addBankAccount takes a whole account number to check its length, and keeps only the last four digits.
func (s Service) addBankAccount(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Bank   string `json:"bank"`
		Number string `json:"account_number"`
		Holder string `json:"account_name"`
	}
	if !decode(w, r, &in) {
		return
	}
	bank, okBank := label(in.Bank, 60)
	holder, okHolder := label(in.Holder, 100)
	if !okBank || !okHolder {
		fail(w, r, 422, "invalid_bank_details")
		return
	}
	if !accountNumber.MatchString(in.Number) {
		fail(w, r, 422, "invalid_account_number")
		return
	}
	if !verified(w, r) {
		return
	}
	out, e := s.Finance.AddBankAccount(r.Context(), principal(r), bank, holder, in.Number[6:])
	s.bankAnswer(w, r, 201, out, e)
}
func (s Service) requestDefault(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok || !verified(w, r) {
		return
	}
	out, e := s.Finance.RequestDefault(r.Context(), principal(r), id)
	s.bankAnswer(w, r, 201, out, e)
}
func (s Service) decideBank(decision string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		reason, ok := s.reason(w, r)
		if !ok {
			return
		}
		out, e := s.Finance.DecideBank(r.Context(), principal(r), id, decision, reason)
		s.bankAnswer(w, r, 200, out, e)
	}
}
