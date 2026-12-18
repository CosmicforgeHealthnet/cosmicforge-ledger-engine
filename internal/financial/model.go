// Package financial is the canonical CUFS instruction model. Applications do not own a ledger.
package financial

import (
	"errors"
	"regexp"
	"strings"
)

const MaxAmountMinor int64 = 100_000_000_000 // Sandbox safety ceiling, not a real risk limit.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var refPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

func ValidID(v string) bool  { return uuidPattern.MatchString(v) }
func ValidKey(v string) bool { return refPattern.MatchString(v) && len(v) >= 12 }

type CreateIntent struct {
	Kind        string `json:"kind"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
	// PaymentID is the payment a refund returns. Omitted when empty so that request
	// hashes stored for other kinds before this field existed still match on replay.
	PaymentID string `json:"payment_id,omitempty"`
}

func (i CreateIntent) Validate() error {
	if i.Kind != "payment" && i.Kind != "refund" && i.Kind != "transfer" {
		return errors.New("unsupported intent kind")
	}
	if i.AmountMinor <= 0 || i.AmountMinor > MaxAmountMinor {
		return errors.New("amount_minor out of range")
	}
	if i.Currency != "NGN" {
		return errors.New("only NGN is enabled in the sandbox")
	}
	if !refPattern.MatchString(i.Reference) {
		return errors.New("invalid reference")
	}
	if i.Kind == "refund" && !ValidID(i.PaymentID) {
		return errors.New("a refund requires the payment_id it returns")
	}
	if i.Kind != "refund" && i.PaymentID != "" {
		return errors.New("payment_id is only valid for a refund")
	}
	return nil
}
func InitialState(kind string) string {
	if kind == "payment" {
		return "created"
	}
	return "approval_pending"
}
func CanDecide(state, maker, checker string) bool {
	return state == "approval_pending" && maker != "" && checker != "" && maker != checker
}
func ActionKey(s string) bool {
	return strings.EqualFold(s, "approve") || strings.EqualFold(s, "reject")
}

type Intent struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	Reference   string `json:"reference"`
	State       string `json:"state"`
	CreatedBy   string `json:"created_by"`
	CreatedAt   string `json:"created_at"`
	Mode        string `json:"mode"`
	PaymentID   string `json:"payment_id,omitempty"`
}
