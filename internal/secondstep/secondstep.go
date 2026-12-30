// Package secondstep makes and checks the codes of the second sign-in step.
package secondstep

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 and every authenticator app use HMAC-SHA1
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
)

const (
	period      = 30
	secretBytes = 20
	// BackupCodes is how many a person gets. Each works once.
	BackupCodes = 10
	backupLen   = 12
)

const errSecret = telemetry.SafeError("authenticator secret cannot be read: was SECOND_STEP_KEY changed?")

// Key is the server's secret. Whoever has only the database cannot make or read any code.
type Key struct{ raw []byte }

func New(secret string) (Key, error) {
	if len(secret) < 32 {
		return Key{}, errors.New("SECOND_STEP_KEY must have at least 32 characters")
	}
	return Key{[]byte(secret)}, nil
}

// derive gives an independent value for each use of the key.
func (k Key) derive(use, value string) []byte {
	m := hmac.New(sha256.New, k.raw)
	m.Write([]byte(use + "\x00" + value))
	return m.Sum(nil)
}
func (k Key) cipher() (cipher.AEAD, error) {
	if len(k.raw) == 0 {
		return nil, telemetry.SafeError("second step key missing")
	}
	b, e := aes.NewCipher(k.derive("authenticator", ""))
	if e != nil {
		return nil, e
	}
	return cipher.NewGCM(b)
}

// Seal encrypts an authenticator secret for one account, so that it cannot be moved to another.
func (k Key) Seal(account string, secret []byte) ([]byte, error) {
	c, e := k.cipher()
	if e != nil {
		return nil, e
	}
	nonce := make([]byte, c.NonceSize())
	_, _ = rand.Read(nonce) // never fails: crypto/rand ends the program instead
	return c.Seal(nonce, nonce, secret, []byte(account)), nil
}
func (k Key) Open(account string, sealed []byte) ([]byte, error) {
	c, e := k.cipher()
	if e != nil {
		return nil, e
	}
	if len(sealed) < c.NonceSize() {
		return nil, errSecret
	}
	out, e := c.Open(nil, sealed[:c.NonceSize()], sealed[c.NonceSize():], []byte(account))
	if e != nil {
		return nil, errSecret
	}
	return out, nil
}

// EmailCode is the six-digit code of one challenge. The API checks it and the worker emails it, each by
// calculating it, so it is never stored and an email that is sent twice has the same code.
func (k Key) EmailCode(challenge string) string {
	return fmt.Sprintf("%06d", binary.BigEndian.Uint64(k.derive("email", challenge))%1_000_000)
}

// NewBackupCodes returns the codes to show once, and the hashes to store.
func (k Key) NewBackupCodes(account string) (codes, hashes []string) {
	for range BackupCodes {
		c := rand.Text()[:backupLen]
		codes = append(codes, c[:4]+"-"+c[4:8]+"-"+c[8:])
		hashes = append(hashes, k.BackupHash(account, c))
	}
	return codes, hashes
}
func (k Key) BackupHash(account, code string) string {
	return hex.EncodeToString(k.derive("backup", account+"\x00"+code))
}

// Clean removes what people add when they type a code, and tells whether it looks like a backup code.
func Clean(code string) (string, bool) {
	code = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(code)))
	return code, len(code) == backupLen
}
func Equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func NewSecret() []byte {
	b := make([]byte, secretBytes)
	_, _ = rand.Read(b)
	return b
}

// Text is the secret as people type it into an app.
func Text(secret []byte) string {
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
}

// URI is what the QR code holds.
func URI(secret []byte, issuer, email string) string {
	return "otpauth://totp/" + url.PathEscape(issuer+":"+email) + "?secret=" + Text(secret) + "&issuer=" + url.PathEscape(issuer)
}

// Code is the app's code for a time step, as RFC 6238 describes.
func Code(secret []byte, step int64) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(step)) // #nosec G115 -- steps are positive
	m := hmac.New(sha1.New, secret)
	m.Write(b[:])
	h := m.Sum(nil)
	o := h[len(h)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(h[o:])&0x7fffffff)%1_000_000)
}
func StepAt(t time.Time) int64 { return t.Unix() / period }

// Match finds the time step of a code. Clocks may differ by one step; used steps are not accepted again.
func Match(secret []byte, code string, now time.Time, last int64) (int64, bool) {
	found, ok := int64(0), false
	for d := int64(-1); d <= 1; d++ {
		step := StepAt(now) + d
		if Equal(Code(secret, step), code) && step > last {
			found, ok = step, true
		}
	}
	return found, ok
}

// CheckoutToken is the secret part of a checkout session's link. It is calculated, so the shop can be given
// the link again, and only its digest is stored: the database alone cannot open a session.
func (k Key) CheckoutToken(session string) string {
	return "cs_test_" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(k.derive("checkout", session))
}

// CardFingerprint recognises one card across sessions, for limits on failed tries, without keeping its number.
func (k Key) CardFingerprint(number string) string {
	return hex.EncodeToString(k.derive("card", number))
}

// WebhookSecret is the secret an endpoint's deliveries are signed with. It is calculated from a random nonce
// that the database keeps, so neither the database nor this key alone can sign. A new nonce is a new secret.
func (k Key) WebhookSecret(endpoint, nonce string) string {
	return "whsec_" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(k.derive("webhook", endpoint+"\x00"+nonce))
}

// ProviderSecret is what a test bank signs its messages with. A real provider brings a secret of its own.
func (k Key) ProviderSecret(code string) []string {
	return []string{base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(k.derive("provider", code+"\x001"))}
}

// IdentityKey signs the statements that tell an app who signed in. Apps check them with its public half.
func (k Key) IdentityKey() ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(k.derive("identity", "1"))
}
