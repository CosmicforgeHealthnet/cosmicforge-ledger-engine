package store

import "testing"

func TestIdOf(t *testing.T) {
	for q, want := range map[string]string{
		"EVT-6ED833EF":                          "6ed833ef",
		"evt_6ed833ef6a0244c98bda78cb0f476c2a":  "6ed833ef-6a02-44c9-8bda-78cb0f476c2a",
		" 6ED833EF-6A02-44C9-8BDA-78CB0F476C2A": "6ed833ef-6a02-44c9-8bda-78cb0f476c2a",
		"pay-1a2b3c4d5e":                        "1a2b3c4d-5e",
		"TEST-abcd":                             "abcd",
	} {
		if got, ok := idOf(q); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", q, got, ok, want)
		}
	}
	for _, q := range []string{"", "abc", "hooks.example.com", "evt_test_x", "6ed833ef6a0244c98bda78cb0f476c2a00", "'; drop"} {
		if got, ok := idOf(q); ok {
			t.Errorf("%q: %q", q, got)
		}
	}
}
