package checkout

import (
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func TestTestCardsAreValidNumbers(t *testing.T) {
	for n := range TestCards {
		if !Luhn(n) {
			t.Fatal(n)
		}
	}
	for _, n := range []string{"4111111111111112", "41111111111", "411111111111111111111", "4111a11111111111", ""} {
		if Luhn(n) {
			t.Fatal(n)
		}
	}
}

func TestCardCheck(t *testing.T) {
	good := Card{Number: "4111 1111 1111 1111", Month: 12, Year: 26, CVC: "123"}
	c, last4, e := good.Check(now)
	if e != nil || c.Outcome != Approved || c.Brand != "visa" || last4 != "1111" {
		t.Fatal(c, last4, e)
	}
	if c, _, e := (Card{Number: "5060-9900-0000-0000-001", Month: 1, Year: 2030, CVC: "000"}).Check(now); e != nil || c.Brand != "verve" || c.Then != Approved {
		t.Fatal(c, e)
	}
	for _, bad := range []Card{
		{Number: "4111111111111112", Month: 12, Year: 26, CVC: "123"}, // check digit
		{Number: good.Number, Month: 11, Year: 26, CVC: "123"},        // expired last month
		{Number: good.Number, Month: 13, Year: 27, CVC: "123"},
		{Number: good.Number, Month: 1, Year: 2060, CVC: "123"},
		{Number: good.Number, Month: 1, Year: 27, CVC: "12"},
		{Number: good.Number, Month: 1, Year: 27, CVC: "12a"},
		{Number: good.Number, Month: 1, Year: 27, CVC: "123", Name: "Ada\nLovelace"},
	} {
		if _, _, e := bad.Check(now); e != ErrCardFormat {
			t.Fatal(bad, e)
		}
	}
	// A real-looking card is refused without saying anything about it.
	if _, last4, e := (Card{Number: "4242424242424242", Month: 1, Year: 27, CVC: "123"}).Check(now); e != ErrNotTestCard || last4 != "" {
		t.Fatal(e)
	}
}

func valid() New {
	return New{AmountMinor: 250000, ReturnURL: "https://shop.example/done?order=7"}
}

func TestNewSessionDefaultsAndChecks(t *testing.T) {
	n := valid()
	in, e := n.Normal()
	if e != nil || n.Currency != "NGN" || n.ExpiresIn != DefaultMinutes || len(n.Methods) != 2 || in.Kind != "payment" || in.AmountMinor != 250000 {
		t.Fatal(n, in, e)
	}
	ok := []func(*New){
		func(n *New) { n.ReturnURL = "http://localhost:3000/done" },
		func(n *New) { n.Methods = []string{"bank_transfer"} },
		func(n *New) { n.Items = []Item{{"Shoes", 1, 200000}, {"Socks", 2, 50000}} },
		func(n *New) { n.Customer = Customer{Email: "ada@example.com", Phone: "+2348012345678"} },
		func(n *New) { n.ExpiresIn = MaxMinutes },
	}
	for i, change := range ok {
		n := valid()
		change(&n)
		if _, e := n.Normal(); e != nil {
			t.Fatal(i, e)
		}
	}
	bad := []func(*New){
		func(n *New) { n.AmountMinor = 0 },
		func(n *New) { n.Currency = "USD" },
		func(n *New) { n.Reference = "has space" },
		func(n *New) { n.ReturnURL = "" },
		func(n *New) { n.ReturnURL = "http://shop.example/done" },
		func(n *New) { n.ReturnURL = "javascript:alert(1)" },
		func(n *New) { n.ReturnURL = "https://user:pass@shop.example/" },
		func(n *New) { n.ReturnURL = "https://shop.example/#x" },
		func(n *New) { n.ReturnURL = "https://shop.example/" + strings.Repeat("a", 2000) },
		func(n *New) { n.Methods = []string{"card", "card"} },
		func(n *New) { n.Methods = []string{"ussd"} },
		func(n *New) { n.Items = []Item{{"Shoes", 1, 100}} },
		func(n *New) { n.Items = []Item{{"", 1, 250000}} },
		func(n *New) { n.Items = []Item{{"Shoes", 0, 250000}} },
		func(n *New) { n.Customer.Email = "Ada <ada@example.com>" },
		func(n *New) { n.Customer.Email = "ada@localhost" },
		func(n *New) { n.Customer.Phone = "0801-234" },
		func(n *New) { n.ExpiresIn = 4 },
		func(n *New) { n.ExpiresIn = MaxMinutes + 1 },
		func(n *New) { n.Description = " padded" },
		func(n *New) { n.ApplicationID = "not-an-id" },
	}
	for i, change := range bad {
		n := valid()
		change(&n)
		if _, e := n.Normal(); e != ErrInvalid {
			t.Fatal(i, n, e)
		}
	}
}

func TestSmallParts(t *testing.T) {
	a := TransferAccount("3b4b7f2c-55a4-4c8e-9b8e-0d6f1c2a9e11")
	if len(a) != 10 || strings.Trim(a, "0123456789") != "" || a != TransferAccount("3b4b7f2c-55a4-4c8e-9b8e-0d6f1c2a9e11") {
		t.Fatal(a)
	}
	if MaskEmail("ada@example.com") != "ad•••@example.com" || MaskEmail("a@example.com") != "a•••@example.com" || MaskEmail("nothing") != "" {
		t.Fatal(MaskEmail("ada@example.com"))
	}
}
