package financial

import (
	"strings"
	"testing"
)

const someone = "11111111-1111-4111-8111-111111111111"

func TestCheckShares(t *testing.T) {
	good := []Share{{To: "recipient", RecipientID: someone, AmountMinor: 85}, {To: "tax", AmountMinor: 5}, {To: "reserve", AmountMinor: 10}}
	if n, e := CheckShares(good); e != nil || n != 100 {
		t.Fatal(n, e)
	}
	for name, bad := range map[string][]Share{
		"none": {}, "zero": {{To: "tax"}}, "below zero": {{To: "tax", AmountMinor: -1}}, "nobody": {{To: "recipient", AmountMinor: 1}}, "unknown": {{To: "me", AmountMinor: 1}},
		"tax with a recipient": {{To: "tax", RecipientID: someone, AmountMinor: 1}}, "twice": {{To: "tax", AmountMinor: 1}, {To: "tax", AmountMinor: 1}},
		"too much": {{To: "tax", AmountMinor: MaxAmountMinor}, {To: "reserve", AmountMinor: 1}}, "too many": make([]Share, MaxShares+1),
	} {
		if _, e := CheckShares(bad); e == nil {
			t.Error(name)
		}
	}
}
func TestLedgerRequestValidation(t *testing.T) {
	for _, good := range []LedgerRequest{{Kind: Reversal, EntryID: someone, Reason: "Wrong doctor"}, {Kind: "set_aside_tax", AmountMinor: 1, Reason: "VAT"}} {
		if e := good.Validate(); e != nil {
			t.Error(good, e)
		}
	}
	for _, bad := range []LedgerRequest{{Kind: Reversal, Reason: "x"}, {Kind: Reversal, EntryID: someone, AmountMinor: 5, Reason: "x"}, {Kind: Reversal, EntryID: someone},
		{Kind: "set_aside_tax", Reason: "x"}, {Kind: "set_aside_tax", AmountMinor: 1, EntryID: someone, Reason: "x"}, {Kind: "gift", AmountMinor: 1, Reason: "x"},
		{Kind: "set_aside_tax", AmountMinor: MaxAmountMinor + 1, Reason: "x"}, {Kind: "set_aside_tax", AmountMinor: 1, Reason: strings.Repeat("x", 201)}} {
		if bad.Validate() == nil {
			t.Error(bad)
		}
	}
	for kind, m := range Moves {
		if AccountNames[m.Debit] == "" || AccountNames[m.Credit] == "" || m.Debit == m.Credit {
			t.Error(kind)
		}
	}
}
