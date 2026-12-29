package financial

import (
	"math"
	"strings"
	"testing"
)

func TestABankStatementAddsUp(t *testing.T) {
	good := func() BankStatement {
		return BankStatement{From: "2026-12-01", To: "2026-12-02", OpeningMinor: 500, ClosingMinor: 1300, Lines: []BankLine{{"2026-12-01", 1000, "PAY-1", ""}, {"2026-12-02", -200, "", "Charge"}}}
	}
	if e := good().Validate(); e != nil {
		t.Fatal(e)
	}
	if e := (BankStatement{From: "2026-12-01", To: "2026-12-01"}).Validate(); e != nil { // a quiet day
		t.Fatal(e)
	}
	for name, change := range map[string]func(*BankStatement){
		"sum":            func(s *BankStatement) { s.ClosingMinor++ },
		"days":           func(s *BankStatement) { s.From = "2026-12-03" },
		"no day":         func(s *BankStatement) { s.To = "" },
		"day outside":    func(s *BankStatement) { s.Lines[0].Day = "2026-11-30" },
		"nothing moved":  func(s *BankStatement) { s.Lines[0].AmountMinor, s.ClosingMinor = 0, 300 },
		"too much":       func(s *BankStatement) { s.Lines[0].AmountMinor = MaxAmountMinor + 1 },
		"overflow":       func(s *BankStatement) { s.OpeningMinor = math.MaxInt64 },
		"two-line text":  func(s *BankStatement) { s.Lines[0].Reference = "a\nb" },
		"long reference": func(s *BankStatement) { s.Lines[0].Reference = strings.Repeat("x", 201) },
		"many lines":     func(s *BankStatement) { s.Lines = make([]BankLine, MaxStatementLines+1) },
	} {
		s := good()
		if change(&s); s.Validate() == nil {
			t.Error(name)
		}
	}
	id := "11111111-1111-4111-8111-111111111111"
	for name, m := range map[string]LineMatch{"nothing": {Reason: "x"}, "no reason": {EntryIDs: []string{id}}, "twice": {EntryIDs: []string{id, id}, Reason: "x"}, "no id": {EntryIDs: []string{"1"}, Reason: "x"},
		"not at the bank": {Kind: "set_aside_tax", Reason: "x"}, "unknown": {Kind: "gift", Reason: "x"}} {
		if m.Validate() == nil {
			t.Error(name)
		}
	}
	for _, m := range []LineMatch{{Kind: "money_found", Reason: "x"}, {EntryIDs: []string{id}, Reason: "x"}, {Kind: "provider_fee", EntryIDs: []string{id}, Reason: "x"}} {
		if e := m.Validate(); e != nil {
			t.Error(e)
		}
	}
}
