package financial

import (
	"strings"
	"testing"
)

func TestNewAccountValidation(t *testing.T) {
	good := NewAccount{Type: Personal, Currency: "NGN", Name: "Ada", Reason: "New customer"}
	bank := NewAccount{Type: Settlement, Currency: "NGN", Name: "Pool", Institution: "Test Bank", Holds: "customer", Reason: "Pool"}
	if good.Validate() != nil || bank.Validate() != nil {
		t.Fatal("refused a good account")
	}
	for name, change := range map[string]func(*NewAccount){
		"type": func(a *NewAccount) { a.Type = "savings" }, "currency": func(a *NewAccount) { a.Currency = "ngn" }, "no name": func(a *NewAccount) { a.Name = "" },
		"long name": func(a *NewAccount) { a.Name = strings.Repeat("a", 101) }, "reference": func(a *NewAccount) { a.Reference = " x" }, "no reason": func(a *NewAccount) { a.Reason = "" },
		"institution": func(a *NewAccount) { a.Institution = "Test Bank" }, "holds": func(a *NewAccount) { a.Holds = "customer" },
	} {
		a := good
		if change(&a); a.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if bank.Holds = "both"; bank.Validate() == nil {
		t.Error("one settlement account for everybody's money was accepted")
	}
}

func TestNewMoveValidation(t *testing.T) {
	a, b := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	good := NewMove{Kind: "transfer", From: a, To: b, AmountMinor: 1, Currency: "NGN", Reason: "Rent"}
	if good.Validate() != nil {
		t.Fatal("refused a good move")
	}
	for name, change := range map[string]func(*NewMove){
		"same": func(m *NewMove) { m.To = a }, "from": func(m *NewMove) { m.From = "x" }, "zero": func(m *NewMove) { m.AmountMinor = 0 }, "large": func(m *NewMove) { m.AmountMinor = MaxAmountMinor + 1 },
		"currency": func(m *NewMove) { m.Currency = "" }, "reason": func(m *NewMove) { m.Reason = "" }, "funding without its number": func(m *NewMove) { m.Kind = "funding" },
	} {
		m := good
		if change(&m); m.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestEveryLedgerAccountHasAClass(t *testing.T) {
	for code := range AccountNames {
		if AccountClass(code) == "" {
			t.Errorf("%s has no class", code)
		}
	}
}
