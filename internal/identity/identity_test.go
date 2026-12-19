package identity

import "testing"

func TestRoles(t *testing.T) {
	if (Principal{Role: "maker"}).Allows("approve") {
		t.Fatal("maker can approve")
	}
	if !(Principal{Role: "checker"}).Allows("approve") {
		t.Fatal("checker cannot approve")
	}
	if (Principal{Role: "auditor"}).Allows("create") {
		t.Fatal("auditor can create")
	}
	if (Principal{Role: "unknown"}).Allows("read") {
		t.Fatal("unknown role allowed")
	}
}
