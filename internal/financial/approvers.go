package financial

import "errors"

// ApprovalLevel says how many people must approve from an amount on.
type ApprovalLevel struct {
	FromMinor int64 `json:"from_minor"`
	Approvers int   `json:"approvers"`
}

// Approvals says how many people must approve something that waits, and how many did.
type Approvals struct {
	Needed int `json:"needed"`
	Given  int `json:"given"`
}

// NewApprovalRule asks to replace the levels of one kind. None: one person is enough for every amount.
type NewApprovalRule struct {
	Kind   string          `json:"kind"` // refund or transfer; a payout is a transfer
	Levels []ApprovalLevel `json:"levels"`
	Reason string          `json:"reason"`
}

func (r NewApprovalRule) Validate() error {
	if r.Kind != "refund" && r.Kind != "transfer" {
		return errors.New("a rule is for refunds or transfers")
	}
	if r.Reason == "" || !validReason(r.Reason) {
		return errors.New("a rule needs a reason")
	}
	if r.Levels == nil || len(r.Levels) > 3 {
		return errors.New("a rule has at most three levels")
	}
	last := ApprovalLevel{0, 1}
	for _, l := range r.Levels {
		if l.FromMinor <= last.FromMinor || l.FromMinor > maxLimit || l.Approvers <= last.Approvers || l.Approvers > 5 {
			return errors.New("amounts and approvers grow from level to level, from 2 to 5 people")
		}
		last = l
	}
	return nil
}

// Most is the largest number of people that the rule asks for.
func (r NewApprovalRule) Most() int {
	if len(r.Levels) == 0 {
		return 1
	}
	return r.Levels[len(r.Levels)-1].Approvers
}
