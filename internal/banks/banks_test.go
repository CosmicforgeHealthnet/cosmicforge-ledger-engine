package banks

import (
	"errors"
	"testing"
)

func TestList(t *testing.T) {
	seen := map[string]bool{}
	for i, b := range List {
		if seen[b.Code] || len(b.Code) != 6 || b.Name == "" || (i > 0 && List[i-1].Name >= b.Name) {
			t.Fatalf("bank %d: %+v", i, b)
		}
		seen[b.Code] = true
		if f, ok := Find(b.Code); !ok || f != b {
			t.Fatal(b)
		}
	}
	if _, ok := Find("044"); ok {
		t.Fatal("found a bank that is not in the list")
	}
}

func TestResolve(t *testing.T) {
	bank := List[0]
	name, e := Resolve(bank, "0123456789")
	if e != nil || name == "" {
		t.Fatal(name, e)
	}
	if again, _ := Resolve(bank, "0123456789"); again != name {
		t.Fatal("the same account got another name")
	}
	if _, e := Resolve(bank, MissingAccount); !errors.Is(e, ErrNotFound) {
		t.Fatal(e)
	}
	if _, e := Resolve(bank, SilentBank); !errors.Is(e, ErrUnavailable) {
		t.Fatal(e)
	}
	for _, n := range []string{"012345678", "01234567890", "01234567x9", ""} {
		if ValidNumber(n) {
			t.Fatal(n)
		}
	}
}
