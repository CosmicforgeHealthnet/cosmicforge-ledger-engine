package identity

import "testing"

func TestRoles(t *testing.T) {
	for _, action := range []string{"read", "create", "approve", "simulate", "team", "manage", "scenario"} {
		if !(Principal{Role: "owner"}).Allows(action) {
			t.Fatal("owner cannot " + action)
		}
	}
	if (Principal{Role: "maker"}).Allows("approve") {
		t.Fatal("maker can approve")
	}
	if !(Principal{Role: "checker"}).Allows("approve") {
		t.Fatal("checker cannot approve")
	}
	if (Principal{Role: "auditor"}).Allows("create") {
		t.Fatal("auditor can create")
	}
	key := Principal{Role: KeyRole}
	if !key.Allows("read") || !key.Allows("create") {
		t.Fatal("a secret key cannot read or create")
	}
	for _, action := range []string{"approve", "simulate", "team", "manage", "scenario"} {
		if key.Allows(action) {
			t.Fatal("a secret key can " + action)
		}
	}
	for role, want := range map[string]bool{"developer": true, "sandbox_operator": true, "maker": false, "checker": false, "auditor": false} {
		if (Principal{Role: role}).Allows("scenario") != want {
			t.Fatal(role + " running scenarios is not " + map[bool]string{true: "allowed", false: "refused"}[want])
		}
	}
	if (Principal{Role: "unknown"}).Allows("read") {
		t.Fatal("unknown role allowed")
	}
}
