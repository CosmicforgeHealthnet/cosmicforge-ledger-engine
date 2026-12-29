package financial

import "errors"

// RiskRule is what the risk check does with one kind of money movement, for one shop or for all. Empty means no rule of
// that sort. CosmicForge writes the rules; shops do not see them.
type RiskRule struct {
	Kind        string `json:"kind"`              // payment, refund, transfer (a payout is a transfer) or settlement
	StopOver    *int64 `json:"stop_over_minor"`   // above it nothing runs
	ReviewOver  *int64 `json:"review_over_minor"` // above it a person of CosmicForge looks first
	ReviewCount *int64 `json:"review_count"`      // after so many in 24 hours a person looks at each
	WaitHours   *int64 `json:"wait_hours"`        // how long a new recipient or a changed settlement account waits
}

func (r RiskRule) Validate() error {
	within := func(v *int64, most int64) bool { return v == nil || (*v >= 1 && *v <= most) }
	switch {
	case r.Kind != "payment" && r.Kind != "refund" && r.Kind != "transfer" && r.Kind != "settlement":
		return errors.New("a rule is for a payment, refund, transfer or settlement")
	case r.Kind == "payment" && (r.ReviewOver != nil || r.ReviewCount != nil || r.WaitHours != nil):
		return errors.New("a payment can only be stopped")
	case r.Kind == "refund" && r.WaitHours != nil:
		return errors.New("a refund has no recipient to wait for")
	case r.Kind == "settlement" && (r.StopOver != nil || r.ReviewOver != nil || r.ReviewCount != nil):
		return errors.New("a settlement can only wait")
	case !within(r.StopOver, maxLimit) || !within(r.ReviewOver, maxLimit) || !within(r.ReviewCount, 1_000_000) || !within(r.WaitHours, 720):
		return errors.New("a number is out of range; hours go up to 720")
	case r.StopOver != nil && r.ReviewOver != nil && *r.ReviewOver > *r.StopOver:
		return errors.New("the amount to review cannot be above the one to stop")
	}
	return nil
}
