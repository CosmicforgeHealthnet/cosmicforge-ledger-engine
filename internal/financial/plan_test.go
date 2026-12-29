package financial

import (
	"strings"
	"testing"
)

func TestPlanValidation(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	split := PlanStep{Type: "split", PaymentID: id, Shares: []Share{{To: "tax", AmountMinor: 5}}}
	payout := PlanStep{Type: "payout", RecipientID: id, AmountMinor: 5, FromShares: true}
	refund := PlanStep{Type: "refund", PaymentID: id, AmountMinor: 5}
	good := func(steps ...PlanStep) NewPlan { return NewPlan{Reason: "Visit", Steps: steps} }
	for _, p := range []NewPlan{good(split), good(payout), good(refund), good(split, split, payout, payout, refund)} {
		if e := p.Validate(); e != nil {
			t.Errorf("%+v: %v", p, e)
		}
	}
	change := func(s PlanStep, f func(*PlanStep)) PlanStep { f(&s); return s }
	many := make([]PlanStep, MaxSteps+1)
	for i := range many {
		many[i] = payout
	}
	for name, p := range map[string]NewPlan{
		"no steps": good(), "too many": good(many...), "no reason": {Steps: []PlanStep{split}}, "long reason": {Reason: strings.Repeat("x", 201), Steps: []PlanStep{split}},
		"bad reference": {Reason: "x", Reference: "a b", Steps: []PlanStep{split}}, "unknown step": good(PlanStep{Type: "gift", AmountMinor: 5}),
		"split after payout": good(payout, split), "payout after refund": good(refund, payout), "two refunds": good(refund, refund),
		"split with amount":     good(change(split, func(s *PlanStep) { s.AmountMinor = 5 })),
		"split without shares":  good(change(split, func(s *PlanStep) { s.Shares = nil })),
		"split without payment": good(change(split, func(s *PlanStep) { s.PaymentID = "" })),
		"payout to nobody":      good(PlanStep{Type: "payout", AmountMinor: 5}),
		"payout with shares":    good(change(payout, func(s *PlanStep) { s.Shares = split.Shares })),
		"payout of nothing":     good(change(payout, func(s *PlanStep) { s.AmountMinor = 0 })),
		"refund to a recipient": good(change(refund, func(s *PlanStep) { s.RecipientID = id })),
	} {
		if p.Validate() == nil {
			t.Error(name)
		}
	}
}
