package financial

import "errors"

// Limit is how much money may leave a shop. Empty means no limit of that sort.
type Limit struct {
	AppliesTo  string `json:"applies_to"` // shop, or a role: then each person or key on their own
	Kind       string `json:"kind"`       // refund or transfer; a payout is a transfer
	PerPayment *int64 `json:"per_payment_minor"`
	PerDay     *int64 `json:"per_day_minor"`
	PerMonth   *int64 `json:"per_month_minor"`
}

// NewLimit asks to replace the limits of one kind. All three empty takes them away.
type NewLimit struct {
	Limit
	Reason string `json:"reason"`
}

// Maximum is what CosmicForge allows at most, for one shop or for all of them.
type Maximum struct {
	Kind       string `json:"kind"`
	PerPayment *int64 `json:"per_payment_minor"`
	PerDay     *int64 `json:"per_day_minor"`
	PerMonth   *int64 `json:"per_month_minor"`
}

const maxLimit = 1_000_000_000_000_000

func (l NewLimit) Validate() error {
	if l.AppliesTo != "shop" && l.AppliesTo != "owner" && l.AppliesTo != "maker" && l.AppliesTo != "api_key" {
		return errors.New("a limit is for the shop, or for each owner, maker or api_key")
	}
	if l.Kind != "refund" && l.Kind != "transfer" {
		return errors.New("a limit is for refunds or transfers")
	}
	if l.Reason == "" || !validReason(l.Reason) {
		return errors.New("a limit needs a reason")
	}
	least := int64(1)
	for _, v := range []*int64{l.PerPayment, l.PerDay, l.PerMonth} {
		if v == nil {
			continue
		}
		if *v < least || *v > maxLimit {
			return errors.New("limits are above zero, and grow from payment to day to month")
		}
		least = *v
	}
	return nil
}
