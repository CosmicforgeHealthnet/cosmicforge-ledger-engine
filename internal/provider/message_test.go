package provider

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestAMessageIsBelievedOnlyWithItsSignature(t *testing.T) {
	now := time.Now()
	bank := Simulator{Code: "simulator", Secrets: []string{"new", "old"}}
	told := Message{EventID: "1", Kind: AboutRequest, About: "key", Status: Succeeded, AmountMinor: 500, Currency: "NGN"}
	header, body := bank.Tell(told, now)
	got, e := bank.Read(header, body, now)
	if e != nil || got.EventID != "1" || got.Kind != AboutRequest || got.About != "key" || got.Status != Succeeded || got.AmountMinor != 500 || got.Currency != "NGN" || got.SignedAt.Unix() != now.Unix() {
		t.Fatal(got, e)
	}
	// While the secret changes, the old one still counts.
	header, body = Simulator{Secrets: []string{"old"}}.Tell(told, now)
	if _, e = bank.Read(header, body, now); e != nil {
		t.Fatal(e)
	}
	fake, text := Simulator{Secrets: []string{"wrong"}}.Tell(told, now)
	twice := http.Header{TestBankSignature: append(header.Values(TestBankSignature), "t=1,v1=00")}
	for name, bad := range map[string]func() error{
		"another secret": func() error { _, e := bank.Read(fake, text, now); return e },
		"changed":        func() error { _, e := bank.Read(header, append([]byte(" "), body...), now); return e },
		"old":            func() error { _, e := bank.Read(header, body, now.Add(6*time.Minute)); return e },
		"early":          func() error { _, e := bank.Read(header, body, now.Add(-6*time.Minute)); return e },
		"none":           func() error { _, e := bank.Read(http.Header{}, body, now); return e },
		"two":            func() error { _, e := bank.Read(twice, body, now); return e },
		"no secret":      func() error { _, e := Simulator{}.Read(header, body, now); return e },
		"empty secret": func() error {
			s := Simulator{Secrets: []string{""}}
			h, b := s.Tell(told, now)
			_, e := s.Read(h, b, now)
			return e
		},
	} {
		if e := bad(); !errors.Is(e, ErrSignature) {
			t.Error(name, e)
		}
	}
	for _, m := range []Message{{Kind: AboutRequest, About: "x"}, {EventID: "1", Kind: AboutCredit}, {EventID: "1", Kind: AboutRequest, About: "x", AmountMinor: -1}, {EventID: "1", Kind: AboutRequest, About: "x", Currency: "NAIRA"}} {
		h, b := bank.Tell(m, now)
		if _, e := bank.Read(h, b, now); !errors.Is(e, ErrMessage) {
			t.Error(m, e)
		}
	}
	h, b := bank.Tell(Message{EventID: "2", Kind: AboutOther}, now)
	if m, e := bank.Read(h, b, now); e != nil || m.Kind != AboutOther || m.Status != Unknown {
		t.Fatal(m, e)
	}
}

func TestATestBankKnowsItsOwnCredits(t *testing.T) {
	a, b := Simulator{Code: "simulator"}, Simulator{Code: Standby}
	c, found, e := a.Credit(t.Context(), a.CreditReference("0123456789", 5000, "7"))
	if e != nil || !found || c != (Credit{"0123456789", 5000, "NGN"}) {
		t.Fatal(c, found, e)
	}
	for _, r := range []string{b.CreditReference("0123456789", 5000, "7"), "SIM-IN-1-x-7", "SIM-IN-1-0-7", "SIM-IN-1", ""} {
		if _, found, e = a.Credit(t.Context(), r); found || e != nil {
			t.Error(r)
		}
	}
}
