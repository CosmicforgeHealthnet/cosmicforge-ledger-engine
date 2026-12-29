package financial

import "testing"

func TestRiskRuleValidation(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	for _, r := range []RiskRule{{Kind: "payment", StopOver: n(1)}, {Kind: "refund", StopOver: n(5), ReviewOver: n(5), ReviewCount: n(1)}, {Kind: "transfer", ReviewOver: n(9), WaitHours: n(720)}, {Kind: "settlement", WaitHours: n(1)}, {Kind: "transfer"}} {
		if e := r.Validate(); e != nil {
			t.Errorf("%+v: %v", r, e)
		}
	}
	for name, r := range map[string]RiskRule{
		"kind": {Kind: "split"}, "payment review": {Kind: "payment", ReviewOver: n(1)}, "refund wait": {Kind: "refund", WaitHours: n(1)}, "settlement stop": {Kind: "settlement", StopOver: n(1)},
		"zero": {Kind: "transfer", StopOver: n(0)}, "too long": {Kind: "transfer", WaitHours: n(721)}, "review above stop": {Kind: "transfer", StopOver: n(1), ReviewOver: n(2)},
	} {
		if r.Validate() == nil {
			t.Error(name)
		}
	}
}
