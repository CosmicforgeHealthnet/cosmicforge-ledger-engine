package financial

import (
	"errors"
	"time"
)

// NewMandate lends one person of the team a permission that their role does not give: to ask for refunds or payouts, or to
// approve them. It has a purpose, amounts and an end.
type NewMandate struct {
	MemberID string `json:"member_id"`
	// Action is ask or approve, and Kind refund or transfer.
	Action  string `json:"action"`
	Kind    string `json:"kind"`
	Purpose string `json:"purpose"`
	// MaxMinor is the most for one request, TotalMinor for all of them together.
	MaxMinor   int64 `json:"max_minor"`
	TotalMinor int64 `json:"total_minor"`
	// RecipientID allows payouts to this recipient only.
	RecipientID string `json:"recipient_id,omitempty"`
	// StartsAt is now when it is left out.
	StartsAt *time.Time `json:"starts_at,omitempty"`
	EndsAt   time.Time  `json:"ends_at"`
}

// LongestMandate is how long a permission can be lent at a time, and how far ahead it can start.
const LongestMandate = 90 * 24 * time.Hour

func (m NewMandate) Validate(now time.Time) error {
	if len(m.MemberID) < 1 || len(m.MemberID) > 200 || (m.Action != "ask" && m.Action != "approve") || (m.Kind != "refund" && m.Kind != "transfer") {
		return errors.New("a lent permission is for one member, to ask for or approve refunds or transfers")
	}
	if m.Purpose == "" || !validReason(m.Purpose) {
		return errors.New("a lent permission needs a purpose")
	}
	if m.MaxMinor < 1 || m.TotalMinor < m.MaxMinor || m.TotalMinor > maxLimit {
		return errors.New("amounts are above zero, and the total is not below the maximum of one request")
	}
	if m.RecipientID != "" && (m.Kind != "transfer" || !ValidID(m.RecipientID)) {
		return errors.New("only transfers have a recipient")
	}
	from := now
	if m.StartsAt != nil {
		from = *m.StartsAt
	}
	if from.After(now.Add(LongestMandate)) || !m.EndsAt.After(from) || !m.EndsAt.After(now) || m.EndsAt.After(from.Add(LongestMandate)) {
		return errors.New("a lent permission ends after it starts, within 90 days")
	}
	return nil
}
