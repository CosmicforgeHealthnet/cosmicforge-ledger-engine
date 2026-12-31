package main

import (
	"io"
	"strings"
	"testing"
)

func TestWrongOptionsShowUsage(t *testing.T) {
	for _, args := range []string{"", "delete", "create", "create -name x", "create -name x -owner 1 -role maker", "set -merchant x -user 1", "remove -merchant x", "list extra", "invite", "disable -user x", "reset-second-step", "list -bad", "maximum -kind refund", "risk -kind refund", "cases x", "decide -request x", "app -code x", "app-secret", "app-stop -merchant x", "apps x", "staff -email x", "staff-stop -email x", "providers x", "provider-messages x", "provider-message-retry -message x", "events -merchant x", "events-waiting x", "event-replay -merchant x -request y", "retention x", "retention-set -kind checkout_details", "provider -code x", "keys x", "key-retire -key x", "key-leaked -reason x"} {
		if e := run(strings.Fields(args), io.Discard); e == nil || !strings.Contains(e.Error(), "Usage:") {
			t.Errorf("%q: %v", args, e)
		}
	}
}

func TestAMaximumNeedsWholeAmounts(t *testing.T) {
	for _, amount := range []string{"1.5", "5,000", "lots", ""} {
		e := run([]string{"maximum", "-merchant", "all", "-kind", "refund", "-payment", amount, "-day", "none", "-month", "none", "-reason", "x"}, io.Discard)
		if e == nil || !strings.Contains(e.Error(), "kobo") {
			t.Errorf("%q: %v", amount, e)
		}
	}
}
