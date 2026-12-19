package main

import (
	"io"
	"strings"
	"testing"
)

func TestWrongOptionsShowUsage(t *testing.T) {
	for _, args := range []string{"", "delete", "create", "create -name x", "create -name x -owner 1 -role maker", "set -merchant x -user 1", "remove -merchant x", "list extra", "invite", "disable -user x", "reset-second-step", "list -bad"} {
		if e := run(strings.Fields(args), io.Discard); e == nil || !strings.Contains(e.Error(), "Usage:") {
			t.Errorf("%q: %v", args, e)
		}
	}
}
