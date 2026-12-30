package financial

import (
	"errors"
	"time"
)

// MaxBatch is how many payouts one batch can have, and MaxAhead how long before it is sent it can be asked for.
const (
	MaxBatch = 200
	MaxAhead = 90 * 24 * time.Hour
)

// BatchPayout is one payout of a batch.
type BatchPayout struct {
	RecipientID string `json:"recipient_id"`
	AmountMinor int64  `json:"amount_minor"`
	FromShares  bool   `json:"from_shares,omitempty"`
	Reference   string `json:"reference,omitempty"`
}

// NewBatch asks for payouts that are approved together. Each is then sent on its own: one that fails does not stop the others.
type NewBatch struct {
	Reference string `json:"reference,omitempty"`
	Reason    string `json:"reason"`
	// SendAt is the moment before which nothing is sent. None: as soon as the batch is approved.
	SendAt  *time.Time    `json:"send_at,omitempty"`
	Payouts []BatchPayout `json:"payouts"`
}

// Request is the transfer behind one payout, with the reason of its batch.
func (b BatchPayout) Request(reason string) CreateIntent {
	return CreateIntent{Kind: "transfer", AmountMinor: b.AmountMinor, Currency: "NGN", RecipientID: b.RecipientID, FromShares: b.FromShares, Reference: b.Reference, Reason: reason}
}

// Validate checks everything except whether SendAt lies ahead: a repeated request is answered after that moment too.
// item is the number of the payout that is wrong, starting at 1, or 0.
func (b NewBatch) Validate() (item int, e error) {
	if b.Reason == "" || !validReason(b.Reason) {
		return 0, errors.New("a batch needs a reason")
	}
	if b.Reference != "" && !refPattern.MatchString(b.Reference) {
		return 0, errors.New("invalid reference")
	}
	if len(b.Payouts) == 0 || len(b.Payouts) > MaxBatch {
		return 0, errors.New("a batch has between 1 and 200 payouts")
	}
	seen := map[string]bool{}
	for i, x := range b.Payouts {
		if x.RecipientID == "" || x.Request(b.Reason).Validate() != nil {
			return i + 1, errors.New("a payout needs recipient_id and amount_minor")
		}
		if x.Reference != "" && seen[x.Reference] {
			return i + 1, errors.New("two payouts have the same reference")
		}
		seen[x.Reference] = true
	}
	return 0, nil
}

// CanSendAt says whether a moment lies ahead, but not too far.
func (b NewBatch) CanSendAt(now time.Time) bool {
	return b.SendAt == nil || (b.SendAt.After(now) && !b.SendAt.After(now.Add(MaxAhead)))
}
