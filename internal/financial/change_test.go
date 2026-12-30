package financial

import (
	"testing"
	"time"
)

func TestChange(t *testing.T) {
	at := time.Now()
	for name, c := range map[string]Change{"no reason": {AmountMinor: 1}, "nothing": {ChangeReason: "x"}, "bad reason": {ChangeReason: " x", AmountMinor: 1}} {
		if c.Validate() == nil {
			t.Error(name)
		}
	}
	old := Intent{Kind: "transfer", AmountMinor: 5, Currency: "NGN", Reason: "Pay", FromShares: true, Recipient: &Payee{ID: "a"}, Reference: "OLD"}
	n := Change{ChangeReason: "x", AmountMinor: 7, ExpiresAt: &at}.Request(old)
	if n.AmountMinor != 7 || n.RecipientID != "a" || !n.FromShares || n.Reason != "Pay" || n.Reference != "" || n.ExpiresAt != &at {
		t.Fatalf("%+v", n)
	}
	if n = (Change{ChangeReason: "x", RecipientID: "b", Reason: "New", Reference: "R"}).Request(old); n.AmountMinor != 5 || n.RecipientID != "b" || n.Reason != "New" || n.Reference != "R" {
		t.Fatalf("%+v", n)
	}
}
