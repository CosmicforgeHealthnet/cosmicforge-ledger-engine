// Package webhook holds what both the API and the sender need: which addresses may receive events, which
// events there are, and how a delivery is signed.
package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Events a shop can choose, with what each means. The order is the order people see.
var Events = []struct{ Type, About string }{
	{"payment.succeeded", "A payment went through"},
	{"payment.failed", "A payment failed and will not go through"},
	{"refund.succeeded", "A refund was given back"},
	{"refund.failed", "A refund was rejected or could not be sent"},
	{"payout.succeeded", "A payout reached the recipient"},
	{"payout.failed", "A payout to a recipient was rejected or could not be sent"},
	{"payout_batch.finished", "A batch of payouts is over: finished, rejected or cancelled"},
	{"plan.succeeded", "Every step of a plan was carried out"},
	{"plan.failed", "A plan was rejected, or a step failed and the steps before it were undone"},
	{"settlement.paid", "Money was paid out to the shop's bank account"},
	{"settlement.reconciled", "A settlement was matched with the bank statement"},
	{"dispute.updated", "A dispute was opened or changed"},
	{"checkout.completed", "A checkout session was paid"},
	{"checkout.expired", "A checkout session closed without payment"},
}

// TestEvent is what "Send test event" sends. Nobody subscribes to it.
const TestEvent = "webhook.test"

// KnownEvent says whether a shop can subscribe to this type.
func KnownEvent(t string) bool {
	return slices.ContainsFunc(Events, func(e struct{ Type, About string }) bool { return e.Type == t })
}

var ErrURL = errors.New("webhook address not allowed")

// CheckURL accepts a public https address without a user name, a fragment or an internal host name.
// Where the name points is checked again on every delivery, at the moment of connecting.
func CheckURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, e := url.Parse(raw)
	if e != nil || len(raw) > 2000 || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Host == "" ||
		strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 127 }) {
		return "", ErrURL
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if p := u.Port(); p != "" {
		if n, e := strconv.Atoi(p); e != nil || n < 1 || n > 65535 {
			return "", ErrURL
		}
	}
	if a, e := netip.ParseAddr(host); e == nil {
		if !Public(a) {
			return "", ErrURL
		}
	} else if !strings.Contains(host, ".") || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		slices.ContainsFunc([]string{".local", ".internal", ".lan", ".home", ".corp", ".intranet", ".private"}, func(s string) bool { return strings.HasSuffix(host, s) }) {
		return "", ErrURL
	}
	return u.String(), nil
}

// blocked are the ranges that are not the public internet: this machine, private networks, the cloud's
// metadata service, carrier networks and the ranges kept for tests and documentation.
var blocked = func() (out []netip.Prefix) {
	for _, p := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4", "::/128", "::1/128", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/32", "2001:db8::/32",
		"2002::/16", "fc00::/7", "fe80::/10", "ff00::/8"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return
}()

// Public says whether an address is on the public internet.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.Zone() != "" {
		return false
	}
	for _, p := range blocked {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// PublicOnly is a dialer's Control: it refuses to connect to anything but the public internet. It runs after
// the name is looked up, on the address actually used, so a name that changes where it points cannot get in.
func PublicOnly(_, address string) error {
	host, _, e := net.SplitHostPort(address)
	if e != nil {
		return ErrURL
	}
	a, e := netip.ParseAddr(host)
	if e != nil || !Public(a) {
		return ErrURL
	}
	return nil
}

// Sign gives the signature header of a body: t=<unix time>,v1=<hex HMAC-SHA256 of "t.body"> for each secret.
// During a rotation the old secret signs too, so a server that still has it keeps accepting deliveries.
func Sign(body []byte, at time.Time, secrets ...string) string {
	t := strconv.FormatInt(at.Unix(), 10)
	out := "t=" + t
	for _, s := range secrets {
		out += ",v1=" + hex.EncodeToString(mac(s, t, body))
	}
	return out
}
func mac(secret, t string, body []byte) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(t + "."))
	m.Write(body)
	return m.Sum(nil)
}

// Tolerance is how old a signature may be before a receiver should refuse it, against replays.
const Tolerance = 5 * time.Minute

// Verify is what a shop's server does with a delivery; it is here so tests and the docs use the same rule.
func Verify(body []byte, header, secret string, now time.Time) bool {
	var t string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "t":
			t = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	n, e := strconv.ParseInt(t, 10, 64)
	if e != nil || now.Sub(time.Unix(n, 0)).Abs() > Tolerance {
		return false
	}
	want := mac(secret, t, body)
	for _, s := range sigs {
		if got, e := hex.DecodeString(s); e == nil && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}
