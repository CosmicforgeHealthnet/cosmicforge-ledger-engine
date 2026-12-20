package password

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestHashAndMatch(t *testing.T) {
	ctx := context.Background()
	a, e := Hash(ctx, "river stone caf\u00e9 42")
	if e != nil || !strings.HasPrefix(a, "$argon2id$v=19$m=32768,t=3,p=1$") || strings.Contains(a, "river") {
		t.Fatal(a, e)
	}
	if b, _ := Hash(ctx, "river stone caf\u00e9 42"); a == b {
		t.Fatal("the same password gave the same hash twice")
	}
	for guess, want := range map[string]bool{"river stone caf\u00e9 42": true, "river stone cafe\u0301 42": true, "river stone cafe 42": false, "": false} {
		if ok, e := Matches(ctx, guess, a); e != nil || ok != want {
			t.Fatalf("%q: %v %v", guess, ok, e)
		}
	}
	if ok, e := Matches(ctx, "anything", ""); ok || e != nil {
		t.Fatal("an unknown account matched", e)
	}
	for _, bad := range []string{"x", "$argon2id$v=19$m=9999999,t=3,p=1$AAAA$AAAA", "$argon2id$v=19$m=1,t=0,p=1$AAAA$AAAA", "$argon2id$v=19$m=8,t=1,p=1$AAAA$AAAA", "$bcrypt$v=19$m=1,t=1,p=1$AAAA$AAAA"} {
		if ok, e := Matches(ctx, "x", bad); ok || e == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for range cap(slots) {
		slots <- struct{}{}
	}
	if _, e := Hash(ended, "x"); !errors.Is(e, context.Canceled) {
		t.Fatal("did not stop waiting", e)
	}
	for range cap(slots) {
		<-slots
	}
}
func TestCheck(t *testing.T) {
	for _, weak := range []string{"", "short-one-1", "aaaaaaaaaaaaaaaa", "password123456", "Cosmicforge2026!", "ada.obi-12345", strings.Repeat("abcdefgh", 17), "bad\xffbytes in here"} {
		if Check(weak, "ada.obi@example.test") == nil {
			t.Errorf("%q accepted", weak)
		}
	}
	for _, good := range []string{"river stone caf\u00e9", "Tr7!kd02-Wq9z", "my password is a long sentence"} {
		if e := Check(good, "ada.obi@example.test"); e != nil {
			t.Errorf("%q refused", good)
		}
	}
}
