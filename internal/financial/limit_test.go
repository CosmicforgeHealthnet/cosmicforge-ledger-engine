package financial

import "testing"

func TestLimitValidation(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	limit := func(who, kind string, payment, day, month *int64) NewLimit {
		return NewLimit{Limit{who, kind, payment, day, month}, "Test"}
	}
	for _, l := range []NewLimit{limit("shop", "refund", n(1), n(1), n(1)), limit("maker", "transfer", n(5), nil, n(9)), limit("api_key", "transfer", nil, nil, nil), limit("owner", "refund", nil, n(maxLimit), nil)} {
		if e := l.Validate(); e != nil {
			t.Errorf("%+v: %v", l, e)
		}
	}
	none := limit("shop", "refund", n(1), nil, nil)
	none.Reason = ""
	for name, l := range map[string]NewLimit{
		"checker": limit("checker", "refund", n(1), nil, nil), "payment": limit("shop", "payment", n(1), nil, nil), "no reason": none, "zero": limit("shop", "refund", n(0), nil, nil),
		"too big": limit("shop", "refund", nil, nil, n(maxLimit+1)), "day under payment": limit("shop", "refund", n(2), n(1), nil), "month under payment": limit("shop", "refund", n(2), nil, n(1)),
	} {
		if l.Validate() == nil {
			t.Error(name)
		}
	}
}
