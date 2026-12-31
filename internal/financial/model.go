// Package financial is the canonical CUFS instruction model. Applications do not own a ledger.
package financial

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const MaxAmountMinor int64 = 100_000_000_000 // Sandbox safety ceiling, not a real risk limit.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var refPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

func ValidID(v string) bool  { return uuidPattern.MatchString(v) }
func ValidKey(v string) bool { return refPattern.MatchString(v) && len(v) >= 12 }

// SystemReference is the reference a record gets when the merchant leaves it empty: the short
// number people see (PAY-, RFD-, TRF-) followed by the rest of the record's id, so it is unique.
func SystemReference(kind, id string) string {
	prefix := map[string]string{"payment": "PAY-", "refund": "RFD-", "transfer": "TRF-"}[kind]
	return prefix + strings.ToUpper(strings.ReplaceAll(id, "-", ""))
}

type CreateIntent struct {
	Kind        string `json:"kind"`
	AmountMinor int64  `json:"amount_minor"`
	Currency    string `json:"currency"`
	// Reference is the merchant's own, such as an order number. Optional: empty means the system makes one.
	Reference string `json:"reference"`
	// PaymentID is the payment a refund returns. Omitted when empty so that request
	// hashes stored for other kinds before this field existed still match on replay.
	PaymentID string `json:"payment_id,omitempty"`
	// What a payment is recognised by later. All optional, and never personal or card data.
	ApplicationID string `json:"application_id,omitempty"`
	CustomerID    string `json:"customer_id,omitempty"`
	Channel       string `json:"channel,omitempty"`
	// Reason says why a refund or transfer is asked for.
	Reason string `json:"reason,omitempty"`
	// RecipientID makes a transfer a payout to one of the shop's recipients. Omitted when empty, as PaymentID.
	RecipientID string `json:"recipient_id,omitempty"`
	// ExpiresAt is when a refund or transfer that was not sent yet closes by itself.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// FromShares pays a recipient what they got from split payments, instead of the shop's own money.
	FromShares bool `json:"from_shares,omitempty"`
	// MandateID is the lent permission that somebody uses to ask for a refund or transfer.
	MandateID string `json:"mandate_id,omitempty"`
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
	// Empty means the system makes one (see SystemReference); anything else must follow the pattern.
	if i.Reference != "" && !refPattern.MatchString(i.Reference) {
		return errors.New("invalid reference")
	}
	if i.Kind == "refund" && !ValidID(i.PaymentID) {
		return errors.New("a refund requires the payment_id it returns")
	}
	if i.Kind != "refund" && i.PaymentID != "" {
		return errors.New("payment_id is only valid for a refund")
	}
	if i.Kind != "payment" && (i.ApplicationID != "" || i.CustomerID != "" || i.Channel != "") {
		return errors.New("payment details are only valid for a payment")
	}
	if (i.ApplicationID != "" && !ValidID(i.ApplicationID)) || (i.CustomerID != "" && !ValidID(i.CustomerID)) {
		return errors.New("invalid application_id or customer_id")
	}
	if i.Channel != "" && !ValidChannel(i.Channel) {
		return errors.New("invalid channel")
	}
	if i.RecipientID != "" && (i.Kind != "transfer" || !ValidID(i.RecipientID)) {
		return errors.New("recipient_id is only valid for a transfer")
	}
	if i.FromShares && i.RecipientID == "" {
		return errors.New("from_shares is only valid for a payout to a recipient")
	}
	if i.MandateID != "" && (i.Kind == "payment" || !ValidID(i.MandateID)) {
		return errors.New("mandate_id is only valid for a refund or transfer")
	}
	if i.ExpiresAt != nil && i.Kind == "payment" {
		return errors.New("expires_at is only valid for a refund or transfer")
	}
	if i.Reason != "" && (i.Kind == "payment" || !validReason(i.Reason)) {
		return errors.New("invalid reason")
	}
	return nil
}
func ValidChannel(v string) bool { return v == "card" || v == "bank_transfer" }
func validReason(v string) bool {
	return utf8.ValidString(v) && utf8.RuneCountInString(v) <= 200 && strings.TrimSpace(v) == v && !strings.ContainsFunc(v, unicode.IsControl)
}

// Fee is the part of an amount that a rate takes, in whole kobo. Half a kobo is rounded up.
func Fee(amountMinor, basisPoints int64) int64 { return (amountMinor*basisPoints + 5000) / 10000 }

// The states of a refund or transfer. Approved is only permission: the money has left when it succeeded.
const (
	ApprovalPending = "approval_pending"
	Approved        = "approved"
	Rejected        = "rejected"
	Processing      = "processing" // the provider was asked, and its answer is not final yet
	Succeeded       = "succeeded"
	Failed          = "failed"
)

func InitialState(kind string) string {
	if kind == "payment" {
		return "created"
	}
	return ApprovalPending
}

// CanDecide keeps people from approving what they asked for themselves. Only an owner may do that.
func CanDecide(state, maker, checker string, owner bool) bool {
	return state == ApprovalPending && maker != "" && checker != "" && (maker != checker || owner)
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
	UpdatedAt   string `json:"updated_at"`
	// PaymentAmountMinor is the size of the payment that a refund returns.
	PaymentAmountMinor int64  `json:"payment_amount_minor,omitempty"`
	ApplicationID      string `json:"application_id,omitempty"`
	Application        string `json:"application,omitempty"`
	CustomerID         string `json:"customer_id,omitempty"`
	Customer           string `json:"customer,omitempty"`
	// CustomerEmail is the email given at the payment's checkout, or for one with none (a saved card charged),
	// at the customer's latest checkout. A refund has its payment's. It is not stored on the intent.
	CustomerEmail  string `json:"customer_email,omitempty"`
	Channel        string `json:"channel,omitempty"`
	Reason         string `json:"reason,omitempty"`
	DecisionReason string `json:"decision_reason,omitempty"`
	// FailureReason says why an approved refund or transfer could not be sent.
	FailureReason string `json:"failure_reason,omitempty"`
	// Hold says why an approved refund or transfer is not sent yet: waiting, because its recipient is new, or in_review,
	// because CosmicForge looks at it first.
	Hold      string `json:"hold,omitempty"`
	HoldUntil string `json:"hold_until,omitempty"`
	// Refunds of a payment that were given back, and those still under way. Together they can never exceed it.
	RefundedMinor      int64 `json:"refunded_minor,omitempty"`
	RefundPendingMinor int64 `json:"refund_pending_minor,omitempty"`
	// SharedMinor is what splits of a payment gave to others or set aside.
	SharedMinor int64 `json:"shared_minor,omitempty"`
	// FeeMinor is what CosmicForge Pay takes, by the price list named in Tariff. No tariff: confirmed before there were fees.
	FeeMinor int64  `json:"fee_minor,omitempty"`
	Tariff   string `json:"tariff,omitempty"`
	// SettlesOn is the day on which a confirmed payment is due to be paid out, and Settlement the batch that did.
	SettlesOn  string `json:"settles_on,omitempty"`
	Settlement string `json:"settlement,omitempty"`
	// A payment can be disputed once. DisputedMinor is what an open dispute holds or a lost one took.
	DisputeID     string `json:"dispute_id,omitempty"`
	DisputeState  string `json:"dispute_state,omitempty"`
	DisputedMinor int64  `json:"disputed_minor,omitempty"`
	// Recipient is who a payout goes to. Only the last four digits of the account are known.
	Recipient *Payee `json:"recipient,omitempty"`
	// FromShares: the payout is paid from what its recipient got from split payments.
	FromShares bool `json:"from_shares,omitempty"`
	// BatchID is the batch that a payout belongs to, and SendAt the moment before which it is not sent.
	BatchID string `json:"batch_id,omitempty"`
	// Approvals says how many people must approve, and how many did, while it waits and more than one is needed.
	Approvals *Approvals `json:"approvals,omitempty"`
	// ExpiresAt is when it closes by itself if it was not sent. Closed says that it ended without an answer from the bank
	// or a decision: cancelled, expired or changed. ReplacedBy and Replaces link a changed request with the new one.
	ExpiresAt    string `json:"expires_at,omitempty"`
	Closed       string `json:"closed,omitempty"`
	ClosedReason string `json:"closed_reason,omitempty"`
	ReplacedBy   string `json:"replaced_by,omitempty"`
	Replaces     string `json:"replaces,omitempty"`
	SendAt       string `json:"send_at,omitempty"`
	// With which lent permission it was asked for, and approved or rejected.
	MandateID         string `json:"mandate_id,omitempty"`
	DecisionMandateID string `json:"decision_mandate_id,omitempty"`
	// CardID is the saved card that a payment charged.
	CardID string `json:"card_id,omitempty"`
}

// Payee is the recipient of a payout, as it was when the payout was asked for and still is: recipients never change.
type Payee struct {
	ID        string  `json:"id"`
	Reference *string `json:"reference"`
	BankCode  string  `json:"bank_code"`
	Bank      string  `json:"bank"`
	Holder    string  `json:"account_name"`
	Last4     string  `json:"last4"`
	State     string  `json:"state"`
}
