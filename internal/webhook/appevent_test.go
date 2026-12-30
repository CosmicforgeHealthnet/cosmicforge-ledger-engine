package webhook

import (
	"crypto/ed25519"
	"testing"
	"time"
)

func TestAnAppsSignature(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(nil)
	other, _, _ := ed25519.GenerateKey(nil)
	now := time.Now()
	header := SignApp([]byte("event"), now, private)
	if !VerifyApp([]byte("event"), header, public, now) || !VerifyApp([]byte("event"), header, public, now.Add(4*time.Minute)) {
		t.Fatal("a good signature was refused")
	}
	if VerifyApp([]byte("other"), header, public, now) || VerifyApp([]byte("event"), header, other, now) || VerifyApp([]byte("event"), header, nil, now) ||
		VerifyApp([]byte("event"), header, public, now.Add(6*time.Minute)) || VerifyApp([]byte("event"), "t=1", public, now) || VerifyApp([]byte("event"), "", public, now) {
		t.Fatal("a bad signature was accepted")
	}
}
