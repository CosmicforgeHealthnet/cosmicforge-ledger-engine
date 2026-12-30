package financial

import (
	"testing"
	"time"
)

func TestBatch(t *testing.T) {
	const to = "11111111-1111-4111-8111-111111111111"
	ok := func() NewBatch {
		return NewBatch{Reason: "Weekly pay", Payouts: []BatchPayout{{RecipientID: to, AmountMinor: 1}, {RecipientID: to, AmountMinor: 2, Reference: "A"}, {RecipientID: to, AmountMinor: 3}}}
	}
	if _, e := ok().Validate(); e != nil {
		t.Fatal(e)
	}
	for name, x := range map[string]struct {
		change func(*NewBatch)
		item   int
	}{
		"no reason":      {func(b *NewBatch) { b.Reason = "" }, 0},
		"bad reference":  {func(b *NewBatch) { b.Reference = "a b" }, 0},
		"nothing":        {func(b *NewBatch) { b.Payouts = nil }, 0},
		"too many":       {func(b *NewBatch) { b.Payouts = make([]BatchPayout, MaxBatch+1) }, 0},
		"no amount":      {func(b *NewBatch) { b.Payouts[1].AmountMinor = 0 }, 2},
		"no recipient":   {func(b *NewBatch) { b.Payouts[2].RecipientID = "" }, 3},
		"same reference": {func(b *NewBatch) { b.Payouts[2].Reference = "A" }, 3},
	} {
		b := ok()
		x.change(&b)
		if item, e := b.Validate(); e == nil || item != x.item {
			t.Errorf("%s: payout %d, %v", name, item, e)
		}
	}
	now := time.Now()
	for ahead, want := range map[time.Duration]bool{0: false, -time.Second: false, time.Second: true, MaxAhead: true, MaxAhead + time.Second: false} {
		b, at := ok(), now.Add(ahead)
		b.SendAt = &at
		if b.CanSendAt(now) != want {
			t.Error(ahead)
		}
	}
}
