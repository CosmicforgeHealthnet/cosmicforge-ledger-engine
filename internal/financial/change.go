package financial

import (
	"errors"
	"time"
)

// DefaultExpiry is how long a refund or transfer waits when nothing else was asked for, and MaxExpiry the longest time.
const (
	DefaultExpiry = 30 * 24 * time.Hour
	MaxExpiry     = 90 * 24 * time.Hour
)

// Change says what is different in the request that takes the place of another one. What is left out stays the same,
// except the reference, which is unique, and the time, which starts again.
type Change struct {
	ChangeReason string     `json:"change_reason"`
	AmountMinor  int64      `json:"amount_minor,omitempty"`
	RecipientID  string     `json:"recipient_id,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	Reference    string     `json:"reference,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

func (c Change) Validate() error {
	if c.ChangeReason == "" || !validReason(c.ChangeReason) {
		return errors.New("a change needs a reason")
	}
	if c.AmountMinor == 0 && c.RecipientID == "" && c.Reason == "" && c.Reference == "" && c.ExpiresAt == nil {
		return errors.New("nothing changes")
	}
	return nil
}

// Request is the new request.
func (c Change) Request(old Intent) CreateIntent {
	n := CreateIntent{Kind: old.Kind, AmountMinor: old.AmountMinor, Currency: old.Currency, PaymentID: old.PaymentID, Reason: old.Reason, FromShares: old.FromShares, Reference: c.Reference, ExpiresAt: c.ExpiresAt}
	if old.Recipient != nil {
		n.RecipientID = old.Recipient.ID
	}
	if c.AmountMinor != 0 {
		n.AmountMinor = c.AmountMinor
	}
	if c.RecipientID != "" {
		n.RecipientID = c.RecipientID
	}
	if c.Reason != "" {
		n.Reason = c.Reason
	}
	return n
}
