package webhook

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestOnlyPublicHTTPSAddresses(t *testing.T) {
	for _, ok := range []string{"https://hooks.example.com/cufs", "https://api.shop.ng:8443/webhooks?src=cufs", "https://8.8.8.8/hook", "https://[2606:4700::1111]/x"} {
		if _, e := CheckURL(ok); e != nil {
			t.Errorf("%s refused", ok)
		}
	}
	for _, bad := range []string{"http://hooks.example.com", "https://localhost/x", "https://app.localhost", "https://127.0.0.1/x", "https://10.1.2.3",
		"https://172.16.0.1", "https://192.168.1.1", "https://169.254.169.254/latest/meta-data", "https://100.64.0.1", "https://[::1]/",
		"https://[fd00::1]/", "https://[::ffff:127.0.0.1]/", "https://0.0.0.0", "https://user:pass@hooks.example.com", "https://hooks.example.com/#x",
		"https://intranet/x", "https://db.internal", "https://printer.local", "https://hooks.example.com:0", "https://hooks.example.com:99999",
		"https://hooks.example.com/a b", "https://hooks.example.com/\x00", "ftp://hooks.example.com", "https://", "https:hooks.example.com",
		"https://" + strings.Repeat("a", 2000) + ".com"} {
		if _, e := CheckURL(bad); e == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestConnectingChecksTheRealAddress(t *testing.T) {
	for addr, ok := range map[string]bool{"8.8.8.8:443": true, "[2606:4700::1111]:443": true, "127.0.0.1:443": false, "10.0.0.5:443": false,
		"169.254.169.254:80": false, "[::1]:443": false, "[::ffff:10.0.0.1]:443": false, "[64:ff9b::a00:1]:443": false, "nonsense": false} {
		if got := PublicOnly("tcp", addr) == nil; got != ok {
			t.Errorf("%s: got %v", addr, got)
		}
	}
	if Public(netip.Addr{}) {
		t.Fatal("no address is public")
	}
}

func TestSignatures(t *testing.T) {
	body, now := []byte(`{"id":"evt_1"}`), time.Unix(1_800_000_000, 0)
	h := Sign(body, now, "whsec_new", "whsec_old")
	if !strings.HasPrefix(h, "t=1800000000,v1=") || strings.Count(h, "v1=") != 2 {
		t.Fatal(h)
	}
	for _, s := range []string{"whsec_new", "whsec_old"} {
		if !Verify(body, h, s, now.Add(time.Minute)) {
			t.Fatal("signature not accepted with", s)
		}
	}
	if Verify(body, h, "whsec_other", now) || Verify([]byte(`{"id":"evt_2"}`), h, "whsec_new", now) || Verify(body, h, "whsec_new", now.Add(6*time.Minute)) ||
		Verify(body, "v1="+strings.Split(h, "v1=")[1], "whsec_new", now) || Verify(body, "", "whsec_new", now) {
		t.Fatal("a wrong, changed, old or partial signature was accepted")
	}
	if !KnownEvent("payment.succeeded") || KnownEvent(TestEvent) || KnownEvent("payment.*") {
		t.Fatal("event names")
	}
}
