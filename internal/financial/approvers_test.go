package financial

import "testing"

func TestApprovalRule(t *testing.T) {
	rule := func(l ...ApprovalLevel) NewApprovalRule {
		return NewApprovalRule{Kind: "transfer", Reason: "Test", Levels: append([]ApprovalLevel{}, l...)}
	}
	for want, r := range map[int]NewApprovalRule{1: rule(), 2: rule(ApprovalLevel{1, 2}), 5: rule(ApprovalLevel{1, 2}, ApprovalLevel{2, 3}, ApprovalLevel{3, 5})} {
		if e := r.Validate(); e != nil || r.Most() != want {
			t.Error(want, e)
		}
	}
	for name, r := range map[string]NewApprovalRule{"nothing": {Kind: "refund", Reason: "x"}, "kind": {Kind: "payment", Reason: "x", Levels: []ApprovalLevel{}}, "reason": {Kind: "refund", Levels: []ApprovalLevel{}},
		"one": rule(ApprovalLevel{1, 1}), "six": rule(ApprovalLevel{1, 6}), "zero": rule(ApprovalLevel{0, 2}), "same amount": rule(ApprovalLevel{1, 2}, ApprovalLevel{1, 3}), "fewer people": rule(ApprovalLevel{1, 3}, ApprovalLevel{2, 3}),
		"four": rule(ApprovalLevel{1, 2}, ApprovalLevel{2, 3}, ApprovalLevel{3, 4}, ApprovalLevel{4, 5})} {
		if r.Validate() == nil {
			t.Error(name)
		}
	}
}
