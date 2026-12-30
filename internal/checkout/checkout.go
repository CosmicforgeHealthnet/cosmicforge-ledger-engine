// Package checkout holds the rules of hosted checkout that need no database: what a shop may ask for,
// and how sandbox test cards behave. A card number is only ever checked here, never stored or logged.
package checkout

import (
	"encoding/json"
	"errors"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
)

// Methods are the ways to pay in the sandbox.
var Methods = []string{"card", "bank_transfer"}

const (
	DefaultMinutes = 60
	MinMinutes     = 5
	MaxMinutes     = 24 * 60
	MaxItems       = 20
	// TransferMinutes is how long a bank transfer account stays open. The live rules are still to be agreed.
	TransferMinutes = 30
	// BankCode is the code that a test card's pretend bank asks for.
	BankCode = "123456"
	// TriesPerBlock failed attempts on one session block it for BlockMinutes.
	TriesPerBlock = 3
	BlockMinutes  = 30
)

var ErrInvalid = errors.New("invalid checkout session")

type Item struct {
	Name        string `json:"name"`
	Quantity    int    `json:"quantity"`
	AmountMinor int64  `json:"amount_minor"` // the line's total
}
type Customer struct {
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
}

// New is what a shop sends to start a checkout.
type New struct {
	AmountMinor   int64    `json:"amount_minor"`
	Currency      string   `json:"currency"`
	Reference     string   `json:"reference,omitempty"`
	Description   string   `json:"description,omitempty"`
	Items         []Item   `json:"items,omitempty"`
	Customer      Customer `json:"customer,omitzero"`
	Methods       []string `json:"methods,omitempty"`
	ReturnURL     string   `json:"return_url"`
	ExpiresIn     int      `json:"expires_in_minutes,omitempty"`
	ApplicationID string   `json:"application_id,omitempty"`
	// CustomerID is one of the shop's customer records. SaveCard offers the customer to keep the card, which needs one.
	CustomerID string `json:"customer_id,omitempty"`
	SaveCard   bool   `json:"save_card,omitempty"`
	// Metadata is the shop's own data about the payment, such as an order id. It is given back to the shop and in
	// webhooks, never shown to the customer. Keep personal data out of it.
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

var phonePattern = regexp.MustCompile(`^\+?[0-9]{7,15}$`)

func text(v string, most int) bool {
	return utf8.ValidString(v) && v != "" && utf8.RuneCountInString(v) <= most && strings.TrimSpace(v) == v && !strings.ContainsFunc(v, unicode.IsControl)
}

// ValidEmail accepts a plain address, such as ada@example.com, and nothing with a name or brackets.
func ValidEmail(v string) bool {
	a, e := mail.ParseAddress(v)
	at := strings.LastIndex(v, "@")
	return e == nil && a.Address == v && len(v) <= 254 && at > 0 && strings.Contains(v[at:], ".") && !strings.ContainsFunc(v, unicode.IsSpace)
}

// ValidReturn accepts https addresses, and http only on the shop's own computer while it tests.
func ValidReturn(v string) bool {
	u, e := url.Parse(v)
	if e != nil || len(v) > 2000 || u.User != nil || u.Fragment != "" || u.Hostname() == "" || strings.ContainsFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return false
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	return u.Scheme == "https" || (u.Scheme == "http" && local)
}

// Normal fills in the defaults and checks everything. It gives the intent the session pays.
func (n *New) Normal() (financial.CreateIntent, error) {
	if n.Currency == "" {
		n.Currency = "NGN"
	}
	if n.ExpiresIn == 0 {
		n.ExpiresIn = DefaultMinutes
	}
	if len(n.Methods) == 0 {
		n.Methods = slices.Clone(Methods)
	}
	in := financial.CreateIntent{Kind: "payment", AmountMinor: n.AmountMinor, Currency: n.Currency, Reference: n.Reference, ApplicationID: n.ApplicationID, CustomerID: n.CustomerID}
	if in.Validate() != nil || n.ExpiresIn < MinMinutes || n.ExpiresIn > MaxMinutes || !ValidReturn(n.ReturnURL) {
		return in, ErrInvalid
	}
	// A card can be saved only for a customer, and only paid for by card.
	if n.SaveCard && (n.CustomerID == "" || !slices.Contains(n.Methods, "card")) {
		return in, ErrInvalid
	}
	if len(n.Metadata) > 0 && !ValidMetadata(n.Metadata) {
		return in, ErrInvalid
	}
	if n.Description != "" && !text(n.Description, 200) {
		return in, ErrInvalid
	}
	for i, m := range n.Methods {
		if !slices.Contains(Methods, m) || slices.Contains(n.Methods[:i], m) {
			return in, ErrInvalid
		}
	}
	if (n.Customer.Email != "" && !ValidEmail(n.Customer.Email)) || (n.Customer.Phone != "" && !phonePattern.MatchString(n.Customer.Phone)) {
		return in, ErrInvalid
	}
	if len(n.Items) > MaxItems {
		return in, ErrInvalid
	}
	var sum int64
	for _, it := range n.Items {
		if !text(it.Name, 100) || it.Quantity < 1 || it.Quantity > 1000 || it.AmountMinor <= 0 || it.AmountMinor > financial.MaxAmountMinor {
			return in, ErrInvalid
		}
		sum += it.AmountMinor
	}
	if len(n.Items) > 0 && sum != n.AmountMinor {
		return in, ErrInvalid
	}
	return in, nil
}

// Card is what the customer types. It lives only for the request.
type Card struct {
	Number string `json:"number"`
	Month  int    `json:"expiry_month"`
	Year   int    `json:"expiry_year"`
	CVC    string `json:"cvc"`
	Name   string `json:"name,omitempty"`
	// Save is the customer's choice to keep the card, when the session offers it.
	Save bool `json:"save_card,omitempty"`
}

// FullYear is the year of an expiry that was typed with two digits.
func (c Card) FullYear() int {
	if c.Year < 100 {
		return c.Year + 2000
	}
	return c.Year
}

// Outcome is what a test card does.
type Outcome int

const (
	Approved Outcome = iota
	Declined
	// AskBank means the pretend bank asks for BankCode first; Then is what happens after the right code.
	AskBank
	// Silent means that nobody answers at first; Then is what becomes of the payment.
	Silent
)

type TestCard struct {
	Brand   string
	Outcome Outcome
	Then    Outcome
	// Later is what charges of the saved card do, when the shop asks for them and no customer is there to give a code.
	Later Outcome
}

// TestCards are the only cards the sandbox takes. Which one is used decides the result, as the design asks.
var TestCards = map[string]TestCard{
	"4111111111111111":    {"visa", Approved, Approved, Approved},
	"5555555555554444":    {"mastercard", AskBank, Approved, Approved},
	"5060990000000000001": {"verve", AskBank, Approved, Approved},
	"4000000000009995":    {"visa", Declined, Declined, Declined},
	"4000000000003006":    {"visa", AskBank, Declined, Declined},
	// Pays at checkout, but later charges of the saved card are declined, as when a card runs out of money.
	"4000000000000341": {"visa", Approved, Approved, Declined},
	// No answer at first, as when a connection breaks. A little later the payment turns out to be paid, or declined.
	"4000000000000259": {"visa", Silent, Approved, Approved},
	"4000000000000267": {"visa", Silent, Declined, Declined},
}

var (
	// ErrCardFormat is a mistake the customer can see and fix: the page also checks it before sending.
	ErrCardFormat = errors.New("invalid card details")
	// ErrNotTestCard is any other number. It is never kept.
	ErrNotTestCard = errors.New("not a test card")
)

// Digits removes the spaces and dashes people type.
func Digits(v string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, v)
}

// Luhn is the check digit that every card number has.
func Luhn(n string) bool {
	if len(n) < 12 || len(n) > 19 {
		return false
	}
	sum := 0
	for i := range len(n) {
		d := int(n[len(n)-1-i] - '0')
		if d < 0 || d > 9 {
			return false
		}
		if i%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

// Check gives the test card that was typed. A wrong format is ErrCardFormat; a real-looking number is ErrNotTestCard.
func (c Card) Check(now time.Time) (TestCard, string, error) {
	n := Digits(c.Number)
	lagos := now.In(time.FixedZone("WAT", 3600))
	year := c.FullYear()
	expired := year < lagos.Year() || (year == lagos.Year() && c.Month < int(lagos.Month()))
	if !Luhn(n) || c.Month < 1 || c.Month > 12 || expired || year > lagos.Year()+20 || len(c.CVC) != 3 || strings.Trim(c.CVC, "0123456789") != "" ||
		(c.Name != "" && !text(c.Name, 100)) {
		return TestCard{}, "", ErrCardFormat
	}
	t, ok := TestCards[n]
	if !ok {
		return TestCard{}, "", ErrNotTestCard
	}
	return t, n[len(n)-4:], nil
}

// TransferAccount is the pretend account number of one session: the same every time it is asked for.
func TransferAccount(session string) string {
	var b strings.Builder
	b.WriteString("99")
	for _, r := range strings.ReplaceAll(session, "-", "") {
		if b.Len() == 10 {
			break
		}
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte(byte('0' + (r-'a')%10))
		}
	}
	return b.String()
}

// TransferBank is the pretend bank of sandbox transfer accounts.
const TransferBank = "CosmicForge Test Bank"

// MaskEmail shows enough of an address for its owner to recognise it.
func MaskEmail(v string) string {
	at := strings.LastIndex(v, "@")
	if at < 1 {
		return ""
	}
	keep := min(2, at)
	return v[:keep] + "•••" + v[at:]
}

// MaxMetadata is the most a session's metadata may take, as JSON.
const MaxMetadata = 4096

// ValidMetadata accepts a JSON object of at most MaxMetadata bytes, or null.
func ValidMetadata(raw json.RawMessage) bool {
	if len(raw) > MaxMetadata {
		return false
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	if v == nil {
		return true
	}
	_, ok := v.(map[string]any)
	return ok
}
