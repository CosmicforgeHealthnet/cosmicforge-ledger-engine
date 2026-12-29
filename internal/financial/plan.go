package financial

import "errors"

// MaxSteps is how many steps one plan can have.
const MaxSteps = 20

// PlanStep is a split of a payment, a payout to a recipient, or a refund of a payment.
type PlanStep struct {
	Type        string  `json:"type"`
	PaymentID   string  `json:"payment_id,omitempty"`
	Shares      []Share `json:"shares,omitempty"`
	RecipientID string  `json:"recipient_id,omitempty"`
	FromShares  bool    `json:"from_shares,omitempty"`
	AmountMinor int64   `json:"amount_minor,omitempty"` // a split has the sum of its shares instead
}

// NewPlan asks for steps that belong together: all of them happen, or the ones that did are undone.
type NewPlan struct {
	Reference string     `json:"reference,omitempty"`
	Reason    string     `json:"reason"`
	Steps     []PlanStep `json:"steps"`
}

// Request is the refund or payout behind a step, with the reason of its plan.
func (s PlanStep) Request(reason string) CreateIntent {
	in := CreateIntent{Kind: "refund", AmountMinor: s.AmountMinor, Currency: "NGN", PaymentID: s.PaymentID, RecipientID: s.RecipientID, FromShares: s.FromShares, Reason: reason}
	if s.Type == "payout" {
		in.Kind = "transfer"
	}
	return in
}

var stepOrder = map[string]int{"split": 1, "payout": 2, "refund": 3}

// Validate also checks the order: splits, payouts, and at most one refund. Splits happen at once when the plan is
// approved. A refund is last because nobody can take it back from a customer.
func (p NewPlan) Validate() error {
	if p.Reason == "" || !validReason(p.Reason) {
		return errors.New("a plan needs a reason")
	}
	if p.Reference != "" && !refPattern.MatchString(p.Reference) {
		return errors.New("invalid reference")
	}
	if len(p.Steps) == 0 || len(p.Steps) > MaxSteps {
		return errors.New("a plan has between 1 and 20 steps")
	}
	before := 0
	for _, s := range p.Steps {
		at := stepOrder[s.Type]
		if at == 0 || at < before || before == stepOrder["refund"] {
			return errors.New("the steps are splits, then payouts, then at most one refund")
		}
		before = at
		if s.Type == "split" {
			if _, e := CheckShares(s.Shares); e != nil {
				return e
			}
			if !ValidID(s.PaymentID) || s.RecipientID != "" || s.FromShares || s.AmountMinor != 0 {
				return errors.New("a split has a payment_id and shares")
			}
			continue
		}
		if len(s.Shares) > 0 || (s.Type == "payout" && s.RecipientID == "") {
			return errors.New("a payout needs recipient_id, and only a split has shares")
		}
		if e := s.Request(p.Reason).Validate(); e != nil {
			return e
		}
	}
	return nil
}
