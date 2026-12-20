// Package password checks and hashes account passwords with Argon2id.
package password

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

var ErrWeak = errors.New("password is too short, too long or too easy to guess")
var errUnreadable = errors.New("unreadable password hash")

const (
	memory  = 32 * 1024 // KiB
	passes  = 3
	lanes   = 1
	saltLen = 16
	keyLen  = 32
)

// slots bounds the memory that simultaneous sign-ins can use.
var slots = make(chan struct{}, 4)

// absent is a hash of a random password. Unknown accounts are checked against it, so that the
// time an answer takes does not show whether an account exists.
var absent = encode(rand.Text(), salt())

func salt() []byte {
	b := make([]byte, saltLen)
	_, _ = rand.Read(b) // never fails: crypto/rand ends the program instead
	return b
}
func key(password string, salt []byte, m, t uint32, p uint8) []byte {
	// The same accented letter can be typed in two ways; treat them as one.
	return argon2.IDKey([]byte(norm.NFC.String(password)), salt, t, m, p, keyLen)
}
func encode(password string, s []byte) string {
	b := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, memory, passes, lanes,
		b.EncodeToString(s), b.EncodeToString(key(password, s, memory, passes, lanes)))
}
func limited(ctx context.Context, fn func()) error {
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-slots }()
	fn()
	return nil
}

// Check refuses passwords that are easy to guess. Length matters more than symbols, so none are required.
func Check(password, email string) error {
	n := utf8.RuneCountInString(password)
	if !utf8.ValidString(password) || n < 12 || n > 128 {
		return ErrWeak
	}
	low := strings.ToLower(password)
	different := map[rune]bool{}
	for _, r := range low {
		different[r] = true
	}
	if len(different) < 6 {
		return ErrWeak
	}
	name, _, _ := strings.Cut(strings.ToLower(email), "@")
	guesses := []string{"password", "passw0rd", "p@ssw", "cosmicforge", "qwertyuiop", "123456789", "1q2w3e4r", "letmein", "iloveyou"}
	if len(name) >= 4 {
		guesses = append(guesses, name)
	}
	for _, g := range guesses {
		// Something easy to guess is fine only as part of a longer password.
		if strings.Contains(low, g) && n-utf8.RuneCountInString(g) < 10 {
			return ErrWeak
		}
	}
	return nil
}

// Hash returns the text to store for a password.
func Hash(ctx context.Context, password string) (out string, e error) {
	e = limited(ctx, func() { out = encode(password, salt()) })
	return out, e
}

// Matches checks a password. An empty hash means there is no such account; it takes just as long.
func Matches(ctx context.Context, password, hash string) (ok bool, e error) {
	known := hash != ""
	if !known {
		hash = absent
	}
	var v int
	var m, t uint32
	var p uint8
	part := strings.Split(hash, "$")
	if len(part) != 6 || part[1] != "argon2id" {
		return false, errUnreadable
	}
	if _, e = fmt.Sscanf(part[2]+" "+part[3], "v=%d m=%d,t=%d,p=%d", &v, &m, &t, &p); e != nil || v != argon2.Version || m > 256*1024 || t < 1 || t > 10 || p < 1 {
		return false, errUnreadable
	}
	s, e1 := base64.RawStdEncoding.DecodeString(part[4])
	want, e2 := base64.RawStdEncoding.DecodeString(part[5])
	if e1 != nil || e2 != nil || len(want) != keyLen {
		return false, errUnreadable
	}
	e = limited(ctx, func() { ok = subtle.ConstantTimeCompare(key(password, s, m, t, p), want) == 1 })
	return ok && known, e
}
