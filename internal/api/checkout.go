package api

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// Limits of the customer's side, which needs no sign-in. Tries to pay also count per network and per card,
// across sessions, because card testers spread their tries. Each try is counted before it is made, so tries
// sent at the same moment cannot get past a limit. A session's own failures are counted in the database.
const (
	checkoutPerMinute   = 120
	triesPerNetwork     = 30
	triesPerCard        = 10
	tryWindow           = time.Hour
	checkoutTokenPrefix = "/pay/"
)

// checkoutLink is the customer's address of a session. It is empty when the key that made it is gone: the customer's own copy still works.
func (s Service) checkoutLink(out store.Session) string {
	token, e := s.Accounts.Steps.CheckoutTokenOf(out.KeyID, out.ID)
	if e != nil {
		return ""
	}
	base := s.CheckoutOrigin
	if base == "" {
		base = s.Origin
	}
	return base + checkoutTokenPrefix + token
}

type shopSession struct {
	store.Session
	URL string `json:"url,omitempty"`
}

func (s Service) withLink(out store.Session) shopSession {
	v := shopSession{Session: out}
	if out.Open() && out.State != "expired" {
		v.URL = s.checkoutLink(out)
	}
	return v
}

func (s Service) createCheckout(w http.ResponseWriter, r *http.Request) {
	k := r.Header.Values("Idempotency-Key")
	if len(k) != 1 || !financial.ValidKey(k[0]) {
		fail(w, r, 400, "invalid_idempotency_key")
		return
	}
	var in checkout.New
	if !decode(w, r, &in) {
		return
	}
	if p := principal(r); p.Role == identity.KeyRole && !keysApp(p, &in.ApplicationID) {
		fail(w, r, 403, "forbidden")
		return
	}
	out, replay, e := s.Finance.CreateCheckout(r.Context(), principal(r), in, k[0], s.Accounts.Steps.CheckoutToken)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	status := 201
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
		status = 200
	}
	write(w, status, s.withLink(out))
}
func (s Service) checkoutSessions(w http.ResponseWriter, r *http.Request) {
	f, ok := filters(w, r, "limit", "offset", "reference")
	if !ok {
		return
	}
	out, total, e := s.Finance.CheckoutSessions(r.Context(), principal(r), f.Reference, f.Limit, f.Offset)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "total": total})
}
func (s Service) checkoutSession(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.CheckoutSession(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, s.withLink(out))
}
func (s Service) cancelCheckout(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) {
		return
	}
	out, e := s.Finance.CancelCheckout(r.Context(), principal(r), id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, s.withLink(out))
}
func (s Service) simulateTransfer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		AmountMinor int64 `json:"amount_minor"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	out, e := s.Finance.SimulateTransfer(r.Context(), principal(r), id, in.AmountMinor)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, s.withLink(out))
}

// The customer's view. It shows what the page needs and nothing the shop keeps to itself.
type customerView struct {
	State        string          `json:"state"`
	Environment  string          `json:"environment"`
	Merchant     merchantView    `json:"merchant"`
	AmountMinor  int64           `json:"amount_minor"`
	Currency     string          `json:"currency"`
	Reference    string          `json:"reference"`
	Description  string          `json:"description,omitempty"`
	Items        []checkout.Item `json:"items"`
	Methods      []string        `json:"methods"`
	ExpiresAt    time.Time       `json:"expires_at"`
	BlockedUntil *time.Time      `json:"blocked_until,omitempty"`
	Customer     customerDetails `json:"customer"`
	Card         *cardView       `json:"card,omitempty"`
	Transfer     *transferView   `json:"transfer,omitempty"`
	PaidAt       *time.Time      `json:"paid_at,omitempty"`
	PaidWith     string          `json:"paid_with,omitempty"`
	// ReturnedMinor is money that goes back to the customer.
	ReturnedMinor int64  `json:"returned_minor"`
	ReturnTo      string `json:"return_to"`
	// CanSaveCard offers the customer to keep the card for later payments to this shop. CardSaved: they did.
	CanSaveCard bool `json:"can_save_card"`
	CardSaved   bool `json:"card_saved"`
	// Pending: the card's bank has not answered yet. The page asks again and offers no other way to pay until it has.
	Pending bool `json:"payment_pending"`
	// Test explains the sandbox: the card or code that is used decides the result.
	Test *testView `json:"test,omitempty"`
}
type merchantView struct {
	Name     string `json:"name"`
	Verified bool   `json:"verified"`
}
type customerDetails struct {
	Email string `json:"email,omitempty"`
	// Locked means the shop sent the address, so it is shown masked and cannot be changed.
	Locked bool `json:"email_locked"`
}
type cardView struct {
	Brand string `json:"brand"`
	Last4 string `json:"last4"`
}
type transferView struct {
	Bank          string    `json:"bank"`
	AccountNumber string    `json:"account_number"`
	AccountName   string    `json:"account_name"`
	DueMinor      int64     `json:"due_minor"`
	ReceivedMinor int64     `json:"received_minor"`
	ExpiresAt     time.Time `json:"expires_at"`
}
type testCard struct {
	Number string `json:"number"`
	Brand  string `json:"brand"`
	Result string `json:"result"`
}
type testView struct {
	Cards    []testCard `json:"cards"`
	BankCode string     `json:"bank_code"`
}

var testCards = func() []testCard {
	result := map[checkout.Outcome]string{checkout.Approved: "approved", checkout.Declined: "declined"}
	var out []testCard
	for _, n := range []string{"4111111111111111", "5555555555554444", "5060990000000000001", "4000000000009995", "4000000000003006", "4000000000000341", "4000000000000259", "4000000000000267"} {
		c := checkout.TestCards[n]
		r := result[c.Outcome]
		if c.Outcome == checkout.AskBank {
			r = "bank code, then " + result[c.Then]
		}
		if c.Outcome == checkout.Silent {
			r = "no answer at first, then " + result[c.Then]
		}
		if c.Then == checkout.Approved && c.Later != checkout.Approved {
			r += "; later charges of the saved card declined"
		}
		out = append(out, testCard{n, c.Brand, r})
	}
	return out
}()

// returnTo is the shop's return address with the session and how it ended. The shop must still ask the API.
func returnTo(v store.Session) string {
	u, e := url.Parse(v.ReturnURL)
	if e != nil {
		return ""
	}
	q := u.Query()
	status := v.State
	if v.Open() && v.State != "expired" {
		status = "open"
	}
	q.Set("checkout_session", v.ID)
	q.Set("status", status)
	u.RawQuery = q.Encode()
	return u.String()
}
func viewOf(l store.CheckoutLink, v store.Session, now time.Time) customerView {
	out := customerView{State: v.State, Environment: "sandbox", Merchant: merchantView{Name: l.Shop}, AmountMinor: v.AmountMinor, Currency: v.Currency,
		Reference: v.Reference, Description: v.Description, Items: v.Items, Methods: v.Methods, ExpiresAt: v.ExpiresAt,
		Customer: customerDetails{Email: v.CustomerEmail, Locked: v.EmailLocked}, ReturnedMinor: v.ReturnedMinor, ReturnTo: returnTo(v), Pending: v.Pending,
		Test: &testView{Cards: testCards, BankCode: checkout.BankCode}}
	if v.EmailLocked {
		out.Customer.Email = checkout.MaskEmail(v.CustomerEmail)
	}
	if v.Blocked(now) && v.Open() {
		out.BlockedUntil = v.BlockedUntil
	}
	if v.CardLast4 != "" {
		out.Card = &cardView{v.CardBrand, v.CardLast4}
	}
	out.CanSaveCard, out.CardSaved = v.SaveCard && v.Open(), v.SavedCardID != ""
	if v.TransferAccount != "" && v.State == "awaiting_transfer" {
		out.Transfer = &transferView{Bank: v.TransferBank, AccountNumber: v.TransferAccount, AccountName: "CosmicForge Pay / " + l.Shop,
			DueMinor: v.AmountMinor - v.ReceivedMinor, ReceivedMinor: v.ReceivedMinor, ExpiresAt: v.ExpiresAt}
	}
	if v.State == "paid" {
		out.PaidAt, out.PaidWith = v.PaidAt, v.Method
	}
	return out
}

// customer finds the session of the link and applies the limits of the customer's side.
func (s Service) customer(w http.ResponseWriter, r *http.Request) (store.CheckoutLink, bool) {
	token := r.PathValue("token")
	if !s.allowedAt(w, r, "checkout:"+client(r), checkoutPerMinute, time.Minute) {
		return store.CheckoutLink{}, false
	}
	l, e := s.Finance.OpenCheckout(r.Context(), token)
	if e != nil {
		s.respondErr(w, r, e)
		return l, false
	}
	return l, s.allowedAt(w, r, "checkout-session:"+l.Session, checkoutPerMinute, time.Minute)
}

// allowedAt is allowed with its own limit and window.
func (s Service) allowedAt(w http.ResponseWriter, r *http.Request, key string, limit int, window time.Duration) bool {
	ok, e := s.Limit.AllowFor(r.Context(), key, limit, window)
	if e != nil {
		s.logFailure(r, "rate_limit_unavailable", e)
		fail(w, r, 503, "rate_limit_unavailable")
		return false
	}
	if !ok {
		s.Metrics.Rejected.Add(1)
		w.Header().Set("Retry-After", strconv.Itoa(int(window.Seconds())))
		fail(w, r, 429, "rate_limited")
	}
	return ok
}
func (s Service) answer(w http.ResponseWriter, r *http.Request, l store.CheckoutLink, v store.Session, e error) {
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, viewOf(l, v, time.Now()))
}
func (s Service) viewCheckout(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.customer(w, r); ok {
		v, e := s.Finance.ViewCheckout(r.Context(), l)
		s.answer(w, r, l, v, e)
	}
}
func (s Service) checkoutEmail(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email string `json:"email"`
	}
	if l, ok := s.customer(w, r); ok && decode(w, r, &in) {
		v, e := s.Finance.SetCheckoutEmail(r.Context(), l, in.Email)
		s.answer(w, r, l, v, e)
	}
}
func (s Service) checkoutTransfer(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.customer(w, r); ok && decode(w, r, &struct{}{}) {
		v, e := s.Finance.PayByTransfer(r.Context(), l)
		s.answer(w, r, l, v, e)
	}
}

// checkoutSimulateTransfer is the sandbox page's button: the pretend bank sends what is still due.
func (s Service) checkoutSimulateTransfer(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.customer(w, r); ok && decode(w, r, &struct{}{}) {
		v, e := s.Finance.CustomerSimulateTransfer(r.Context(), l)
		s.answer(w, r, l, v, e)
	}
}
func (s Service) checkoutBack(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.customer(w, r); ok && decode(w, r, &struct{}{}) {
		v, e := s.Finance.ChooseAgain(r.Context(), l)
		s.answer(w, r, l, v, e)
	}
}
func (s Service) checkoutCancel(w http.ResponseWriter, r *http.Request) {
	if l, ok := s.customer(w, r); ok && decode(w, r, &struct{}{}) {
		v, e := s.Finance.CustomerCancel(r.Context(), l)
		s.answer(w, r, l, v, e)
	}
}

// mayTry counts a try to pay for this network and this card, and refuses it past the limits. Refusals are logged for the team.
func (s Service) mayTry(w http.ResponseWriter, r *http.Request, l store.CheckoutLink, card string) bool {
	keys := map[string]int{"checkout-try-net:" + client(r): triesPerNetwork}
	if card != "" {
		keys["checkout-try-card:"+card] = triesPerCard
	}
	for key, limit := range keys {
		ok, e := s.Limit.AllowFor(r.Context(), key, limit, tryWindow)
		if e != nil {
			s.logFailure(r, "rate_limit_unavailable", e)
			fail(w, r, 503, "rate_limit_unavailable")
			return false
		}
		if !ok {
			s.Metrics.Rejected.Add(1)
			id, _ := r.Context().Value(ridKey{}).(string)
			s.Log.Warn("checkout tries blocked", "request_id", id, "route", r.Pattern, "shop", l.Tenant)
			fail(w, r, 423, "temporarily_blocked")
			return false
		}
	}
	return true
}

// attempted answers a try to pay. A failure never says which detail was wrong.
func (s Service) attempted(w http.ResponseWriter, r *http.Request, l store.CheckoutLink, a store.Attempt, v store.Session, e error) {
	switch {
	case e != nil:
		s.respondErr(w, r, e)
	case a == store.Declined || a == store.WrongCode || a == store.Blocked:
		code := map[store.Attempt]string{store.Declined: "card_declined", store.WrongCode: "bank_code_wrong", store.Blocked: "temporarily_blocked"}[a]
		fail(w, r, map[store.Attempt]int{store.Declined: 402, store.WrongCode: 422, store.Blocked: 423}[a], code)
	case a == store.Pending:
		write(w, 202, viewOf(l, v, time.Now()))
	default:
		write(w, 200, viewOf(l, v, time.Now()))
	}
}
func (s Service) checkoutCard(w http.ResponseWriter, r *http.Request) {
	var in checkout.Card
	l, ok := s.customer(w, r)
	if !ok || !decode(w, r, &in) {
		return
	}
	if !s.mayTry(w, r, l, s.Accounts.Steps.CardFingerprint(checkout.Digits(in.Number))) {
		return
	}
	card, last4, e := in.Check(time.Now())
	month, year, save := in.Month, in.FullYear(), in.Save
	in = checkout.Card{} // not kept a moment longer than needed
	switch {
	case errors.Is(e, checkout.ErrCardFormat):
		fail(w, r, 422, "invalid_card")
		return
	case errors.Is(e, checkout.ErrNotTestCard):
		// Only test cards work here. Counted like a decline, because card testers try real numbers.
		a, e := s.Finance.CheckoutFailed(r.Context(), l)
		if e != nil {
			s.respondErr(w, r, e)
			return
		}
		if a == store.Blocked {
			fail(w, r, 423, "temporarily_blocked")
			return
		}
		fail(w, r, 422, "test_card_required")
		return
	}
	a, v, e := s.Finance.PayByCard(r.Context(), l, card, last4, month, year, save)
	s.attempted(w, r, l, a, v, e)
}
func (s Service) checkoutAuthorise(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	l, ok := s.customer(w, r)
	if !ok || !decode(w, r, &in) || !s.mayTry(w, r, l, "") {
		return
	}
	a, v, e := s.Finance.Authorise(r.Context(), l, in.Code)
	s.attempted(w, r, l, a, v, e)
}
