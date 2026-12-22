package financial

import (
	"strings"
	"testing"
)

func TestIntentValidation(t *testing.T) {
	good := CreateIntent{Kind: "payment", AmountMinor: 5000000, Currency: "NGN", Reference: "ORDER-001"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	const id = "0b0e4c9e-5f0c-4c54-9a51-0d7c1f1d2a3b"
	refund := CreateIntent{Kind: "refund", AmountMinor: 1, Currency: "NGN", Reference: "REF", PaymentID: id, Reason: "Duplicate – item"}
	if err := refund.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []CreateIntent{
		{Kind: "payment", AmountMinor: 0, Currency: "NGN", Reference: "REF", PaymentID: ""}, {Kind: "payment", AmountMinor: -1, Currency: "NGN", Reference: "REF", PaymentID: ""}, {Kind: "payment", AmountMinor: MaxAmountMinor + 1, Currency: "NGN", Reference: "REF", PaymentID: ""},
		{Kind: "payment", AmountMinor: 1, Currency: "USD", Reference: "REF", PaymentID: ""}, {Kind: "unknown", AmountMinor: 1, Currency: "NGN", Reference: "REF", PaymentID: ""}, {Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: "bad ref", PaymentID: ""},
		{Kind: "refund", AmountMinor: 1, Currency: "NGN", Reference: "REF", PaymentID: ""}, {Kind: "refund", AmountMinor: 1, Currency: "NGN", Reference: "REF", PaymentID: "nope"}, {Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: "REF", PaymentID: id}, {Kind: "transfer", AmountMinor: 1, Currency: "NGN", Reference: "REF", PaymentID: id},
		{Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: "REF", Channel: "cash"}, {Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: "REF", CustomerID: "x"},
		{Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: "REF", ApplicationID: "x"}, {Kind: "payment", AmountMinor: 1, Currency: "NGN", Reference: "REF", Reason: "why"},
		{Kind: "transfer", AmountMinor: 1, Currency: "NGN", Reference: "REF", Channel: "card"}, {Kind: "transfer", AmountMinor: 1, Currency: "NGN", Reference: "REF", Reason: "a\nb"},
		{Kind: "transfer", AmountMinor: 1, Currency: "NGN", Reference: "REF", Reason: " "}, {Kind: "transfer", AmountMinor: 1, Currency: "NGN", Reference: "REF", Reason: strings.Repeat("a", 201)},
	}
	for _, x := range cases {
		if x.Validate() == nil {
			t.Fatalf("accepted invalid %+v", x)
		}
	}
}
func TestFee(t *testing.T) {
	for _, x := range [][3]int64{{7_500_000, 150, 112_500}, {2500, 150, 38}, {1, 150, 0}, {33, 150, 0}, {34, 150, 1}, {100, 0, 0}, {MaxAmountMinor, 1000, MaxAmountMinor / 10}} {
		if got := Fee(x[0], x[1]); got != x[2] {
			t.Errorf("%d at %d: %d, want %d", x[0], x[1], got, x[2])
		}
	}
}
func TestMakerChecker(t *testing.T) {
	if CanDecide("approval_pending", "same", "same", false) {
		t.Fatal("self approval accepted")
	}
	if !CanDecide("approval_pending", "same", "same", true) {
		t.Fatal("an owner may decide on their own request")
	}
	if !CanDecide("approval_pending", "one", "two", false) {
		t.Fatal("independent approval refused")
	}
	if CanDecide("approved", "one", "two", true) {
		t.Fatal("invalid transition")
	}
}
func TestEmptyReferenceIsMadeBySystem(t *testing.T) {
	if (CreateIntent{Kind: "payment", AmountMinor: 1, Currency: "NGN"}).Validate() != nil {
		t.Fatal("an empty reference must be allowed")
	}
	id := "0f8fad5b-d9cb-469f-a165-70867728950e"
	got := SystemReference("refund", id)
	if got != "RFD-0F8FAD5BD9CB469FA16570867728950E" || !refPattern.MatchString(got) {
		t.Fatalf("system reference %q", got)
	}
}
func FuzzReference(f *testing.F) {
	f.Add("ORDER-001")
	f.Add("")
	f.Add("hello <script>")
	f.Fuzz(func(t *testing.T, s string) {
		i := CreateIntent{Kind: "payment", AmountMinor: 100, Currency: "NGN", Reference: s}
		if i.Validate() == nil && len(s) > 100 {
			t.Fatal("invalid reference accepted")
		}
	})
}
