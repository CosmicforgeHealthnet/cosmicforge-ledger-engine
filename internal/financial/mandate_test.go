package financial

import (
	"testing"
	"time"
)

func TestValidateMandate(t *testing.T) {
	now := time.Now()
	good := NewMandate{MemberID: "m", Action: "ask", Kind: "refund", Purpose: "Holiday", MaxMinor: 1, TotalMinor: 1, EndsAt: now.Add(time.Hour)}
	if e := good.Validate(now); e != nil {
		t.Fatal(e)
	}
	late, past := now.Add(LongestMandate+time.Hour), now.Add(-time.Hour)
	for name, change := range map[string]func(*NewMandate){
		"nobody": func(m *NewMandate) { m.MemberID = "" }, "action": func(m *NewMandate) { m.Action = "read" }, "kind": func(m *NewMandate) { m.Kind = "payment" },
		"purpose": func(m *NewMandate) { m.Purpose = "" }, "nothing": func(m *NewMandate) { m.MaxMinor = 0 }, "total below one": func(m *NewMandate) { m.MaxMinor = 2 },
		"too much": func(m *NewMandate) { m.TotalMinor = maxLimit + 1 }, "recipient of a refund": func(m *NewMandate) { m.RecipientID = "0198a000-0000-7000-8000-000000000000" },
		"no end": func(m *NewMandate) { m.EndsAt = time.Time{} }, "too long": func(m *NewMandate) { m.EndsAt = late }, "starts too late": func(m *NewMandate) { m.StartsAt, m.EndsAt = &late, late.Add(time.Hour) },
		"already over": func(m *NewMandate) { from := past.Add(-time.Hour); m.StartsAt, m.EndsAt = &from, past },
	} {
		m := good
		change(&m)
		if m.Validate(now) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
