package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/webhook"
)

// What a message is about.
const (
	AboutRequest = "request" // something we asked for, by our own key
	AboutCredit  = "credit"  // money that came in, by the provider's reference
	AboutOther   = "other"   // nothing that we use
)

var (
	// ErrSignature means that nobody can tell who sent this message, or that it is too old.
	ErrSignature = errors.New("the signature of the message is not right")
	// ErrMessage means that the provider sent it, but it cannot be read.
	ErrMessage = errors.New("the message cannot be read")
)

// Message is what a provider told us without being asked, in our own words. It is a reason to ask, never proof.
type Message struct {
	EventID     string // the provider's number of the message
	Kind        string
	About       string // our key, or the reference of the money
	Status      Outcome
	AmountMinor int64  // zero when it does not say
	Currency    string // empty when it does not say
	HappenedAt  time.Time
	SignedAt    time.Time
}

// Messenger checks who sent a message and translates it. What each provider signs, and how, is known only here.
type Messenger interface {
	Read(header http.Header, body []byte, now time.Time) (Message, error)
}

// Credit is money that a customer sent to one of our addresses.
type Credit struct {
	Account     string
	AmountMinor int64
	Currency    string
}

// Credits looks up money that came in. found is false when the provider does not know the reference.
type Credits interface {
	Credit(ctx context.Context, reference string) (c Credit, found bool, e error)
}

// Connected are the same providers as Sandbox, but they can also send messages. secrets gives what each one signs with, the newest first.
func Connected(secrets func(code string) []string) []Provider {
	var all []Provider
	for _, p := range Sandbox {
		s := Simulator{Code: p.Code, Secrets: secrets(p.Code)}
		p.Out, p.Cards, p.In, p.Names, p.Messages, p.Credits = s, s, s, s, s, s
		all = append(all, p)
	}
	return all
}

// TestBankSignature is the header in which the test banks sign.
const TestBankSignature = "X-Test-Bank-Signature"

// note is how the test banks write. They have words of their own, as real ones do.
type note struct {
	Number  string    `json:"notification_no"`
	Event   string    `json:"event"`
	Subject string    `json:"ref"`
	Result  string    `json:"result"`
	Kobo    int64     `json:"amount_kobo,omitempty"`
	Money   string    `json:"currency,omitempty"`
	When    time.Time `json:"when"`
}

var (
	noteEvents  = map[string]string{"TRANSACTION_UPDATE": AboutRequest, "ACCOUNT_CREDITED": AboutCredit}
	noteResults = map[string]Outcome{"SUCCESSFUL": Succeeded, "DECLINED": Failed}
)

func (s Simulator) Read(header http.Header, body []byte, now time.Time) (Message, error) {
	signatures := header.Values(TestBankSignature)
	signed := false
	for _, secret := range s.Secrets {
		signed = signed || (secret != "" && len(signatures) == 1 && webhook.Verify(body, signatures[0], secret, now))
	}
	if !signed {
		return Message{}, ErrSignature
	}
	var n note
	if json.Unmarshal(body, &n) != nil || n.Number == "" || len(n.Number) > 200 || len(n.Subject) > 200 || n.Kobo < 0 || (n.Money != "" && len(n.Money) != 3) {
		return Message{}, ErrMessage
	}
	m := Message{EventID: n.Number, Kind: AboutOther, About: n.Subject, Status: Unknown, AmountMinor: n.Kobo, Currency: n.Money, HappenedAt: n.When}
	if kind, ok := noteEvents[n.Event]; ok {
		m.Kind = kind
	}
	if m.Kind != AboutOther && m.About == "" {
		return Message{}, ErrMessage
	}
	if o, ok := noteResults[n.Result]; ok {
		m.Status = o
	}
	t, _, _ := strings.Cut(strings.TrimPrefix(signatures[0], "t="), ",")
	seconds, _ := strconv.ParseInt(t, 10, 64)
	m.SignedAt = time.Unix(seconds, 0)
	return m, nil
}

// Tell writes and signs a message as the test bank does. It sends nothing.
func (s Simulator) Tell(m Message, at time.Time) (http.Header, []byte) {
	n := note{Number: m.EventID, Event: "SOMETHING_ELSE", Subject: m.About, Result: "PENDING", Kobo: m.AmountMinor, Money: m.Currency, When: at.UTC().Truncate(time.Second)}
	for word, kind := range noteEvents {
		if kind == m.Kind {
			n.Event = word
		}
	}
	for word, o := range noteResults {
		if o == m.Status {
			n.Result = word
		}
	}
	body, _ := json.Marshal(n)
	return http.Header{TestBankSignature: {webhook.Sign(body, at, s.Secrets[0])}}, body
}

func (s Simulator) creditPrefix() string {
	if s.Code == Standby {
		return "SBY-IN-"
	}
	return "SIM-IN-"
}

// CreditReference names money that came in. The test banks remember nothing, so the name says it all: account, amount and a number.
func (s Simulator) CreditReference(account string, amount int64, number string) string {
	return s.creditPrefix() + account + "-" + strconv.FormatInt(amount, 10) + "-" + number
}
func (s Simulator) Credit(_ context.Context, reference string) (Credit, bool, error) {
	rest, ours := strings.CutPrefix(reference, s.creditPrefix())
	parts := strings.Split(rest, "-")
	if !ours || len(parts) != 3 {
		return Credit{}, false, nil
	}
	amount, e := strconv.ParseInt(parts[1], 10, 64)
	if e != nil || amount <= 0 {
		return Credit{}, false, nil
	}
	return Credit{Account: parts[0], AmountMinor: amount, Currency: "NGN"}, true, nil
}
