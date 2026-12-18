package financial

import "testing"

func TestIntentValidation(t *testing.T) {
	good := CreateIntent{Kind: "payment", AmountMinor: 5000000, Currency: "NGN", Reference: "ORDER-001"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	const id = "0b0e4c9e-5f0c-4c54-9a51-0d7c1f1d2a3b"
	refund := CreateIntent{"refund", 1, "NGN", "REF", id}
	if err := refund.Validate(); err != nil {
		t.Fatal(err)
	}
	cases := []CreateIntent{
		{"payment", 0, "NGN", "REF", ""}, {"payment", -1, "NGN", "REF", ""}, {"payment", MaxAmountMinor + 1, "NGN", "REF", ""},
		{"payment", 1, "USD", "REF", ""}, {"unknown", 1, "NGN", "REF", ""}, {"payment", 1, "NGN", "bad ref", ""},
		{"refund", 1, "NGN", "REF", ""}, {"refund", 1, "NGN", "REF", "nope"}, {"payment", 1, "NGN", "REF", id}, {"transfer", 1, "NGN", "REF", id},
	}
	for _, x := range cases {
		if x.Validate() == nil {
			t.Fatalf("accepted invalid %+v", x)
		}
	}
}
func TestMakerChecker(t *testing.T) {
	if CanDecide("approval_pending", "same", "same") {
		t.Fatal("self approval accepted")
	}
	if !CanDecide("approval_pending", "one", "two") {
		t.Fatal("independent approval refused")
	}
	if CanDecide("approved", "one", "two") {
		t.Fatal("invalid transition")
	}
}
func FuzzReference(f *testing.F) {
	f.Add("ORDER-001")
	f.Add("")
	f.Add("hello <script>")
	f.Fuzz(func(t *testing.T, s string) {
		i := CreateIntent{Kind: "payment", AmountMinor: 100, Currency: "NGN", Reference: s}
		if i.Validate() == nil && (len(s) == 0 || len(s) > 100) {
			t.Fatal("invalid reference accepted")
		}
	})
}
