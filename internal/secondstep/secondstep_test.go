package secondstep

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func key(t *testing.T, s string) Key {
	t.Helper()
	k, e := New(strings.Repeat(s, 32))
	if e != nil {
		t.Fatal(e)
	}
	return k
}

// The published test values of RFC 6238, cut to six digits: what Google and Microsoft Authenticator show.
func TestCodesFollowTheStandard(t *testing.T) {
	secret := []byte("12345678901234567890")
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130"} {
		if got := Code(secret, StepAt(time.Unix(at, 0))); got != want {
			t.Errorf("at %d: %s, want %s", at, got, want)
		}
	}
	if u := URI(secret, "CosmicForge Pay", "ada@x.test"); u != "otpauth://totp/CosmicForge%20Pay:ada@x.test?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer=CosmicForge%20Pay" {
		t.Error(u)
	}
}
func TestMatch(t *testing.T) {
	secret, now := NewSecret(), time.Unix(1_800_000_000, 0)
	s := StepAt(now)
	for d, want := range map[int64]bool{-2: false, -1: true, 0: true, 1: true, 2: false} {
		if _, ok := Match(secret, Code(secret, s+d), now, 0); ok != want {
			t.Errorf("step %d: %v", d, ok)
		}
	}
	if _, ok := Match(secret, Code(secret, s), now, s); ok {
		t.Error("a used code was accepted")
	}
	if got, ok := Match(secret, Code(secret, s+1), now, s); !ok || got != s+1 {
		t.Error("the next code was refused")
	}
	if _, ok := Match(secret, "", now, 0); ok {
		t.Error("an empty code was accepted")
	}
}
func TestSecretsNeedTheKeyAndTheAccount(t *testing.T) {
	a, b, secret := key(t, "a"), key(t, "b"), NewSecret()
	sealed, e := a.Seal("one", secret)
	if e != nil || len(sealed) != 48 || strings.Contains(string(sealed), string(secret)) {
		t.Fatal(len(sealed), e)
	}
	if got, e := a.Open("one", sealed); e != nil || string(got) != string(secret) {
		t.Fatal(e)
	}
	if _, e = a.Open("two", sealed); e == nil {
		t.Error("another account could use it")
	}
	if _, e = b.Open("one", sealed); e == nil {
		t.Error("another key could read it")
	}
	if _, e = a.Open("one", nil); e == nil {
		t.Error("nothing was read")
	}
	if _, e = (Key{}).Seal("one", secret); e == nil {
		t.Error("a missing key was used")
	}
	if _, e = New("short"); e == nil {
		t.Error("a short key was accepted")
	}
}
func TestEmailAndBackupCodes(t *testing.T) {
	a, b := key(t, "a"), key(t, "b")
	if c := a.EmailCode("x"); !regexp.MustCompile(`^\d{6}$`).MatchString(c) || c != a.EmailCode("x") || (c == a.EmailCode("y") && c == b.EmailCode("x")) {
		t.Error(c)
	}
	codes, hashes := a.NewBackupCodes("one")
	if len(codes) != 10 || len(hashes) != 10 || codes[0] == codes[1] {
		t.Fatal(codes)
	}
	typed, backup := Clean(" " + strings.ToLower(strings.ReplaceAll(codes[0], "-", " ")))
	if !backup || a.BackupHash("one", typed) != hashes[0] || a.BackupHash("two", typed) == hashes[0] || b.BackupHash("one", typed) == hashes[0] {
		t.Error("backup code")
	}
	if c, backup := Clean(" 123 456 "); c != "123456" || backup {
		t.Error(c)
	}
}
