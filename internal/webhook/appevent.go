package webhook

import (
	"crypto/ed25519"
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// SignApp gives the signature header of an event that an app sends: t=<unix time>,ed25519=<base64url signature of "t.body">.
// Only the app has the key, so what it signed can be shown later to be its own words.
func SignApp(body []byte, at time.Time, key ed25519.PrivateKey) string {
	t := strconv.FormatInt(at.Unix(), 10)
	return "t=" + t + ",ed25519=" + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, append([]byte(t+"."), body...)))
}

// VerifyApp checks the header with the app's public key. An old signature is refused, against replays.
func VerifyApp(body []byte, header string, key ed25519.PublicKey, now time.Time) bool {
	at, sig, ok := strings.Cut(header, ",ed25519=")
	t, timed := strings.CutPrefix(at, "t=")
	n, e := strconv.ParseInt(t, 10, 64)
	if !ok || !timed || e != nil || len(key) != ed25519.PublicKeySize || now.Sub(time.Unix(n, 0)).Abs() > Tolerance {
		return false
	}
	s, e := base64.RawURLEncoding.DecodeString(sig)
	return e == nil && ed25519.Verify(key, append([]byte(t+"."), body...), s)
}
