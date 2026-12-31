package financial

import (
	"testing"
	"time"
)

func TestSignal(t *testing.T) {
	now, id := time.Now(), "11111111-1111-4111-8111-111111111111"
	note, long := "Ada has the flu", "ref-1"
	good := Signal{ID: id, Person: id, Kind: "mule", Strength: "suspected", Reference: &long, SeenAt: now}
	if e := good.Validate(now); e != nil {
		t.Fatal(e)
	}
	for name, change := range map[string]func(*Signal){"id": func(s *Signal) { s.ID = "1" }, "person": func(s *Signal) { s.Person = "" }, "kind": func(s *Signal) { s.Kind = "" },
		"strength": func(s *Signal) { s.Strength = "maybe" }, "words": func(s *Signal) { s.Reference = &note }, "future": func(s *Signal) { s.SeenAt = now.Add(time.Hour) }, "no time": func(s *Signal) { s.SeenAt = time.Time{} }} {
		bad := good
		change(&bad)
		if bad.Validate(now) == nil {
			t.Error(name)
		}
	}
	if (SignalEnd{id, "mistake"}).Validate() != nil || (SignalEnd{id, "because"}).Validate() == nil || (SignalEnd{"1", "solved"}).Validate() == nil {
		t.Error("ending a signal")
	}
	if (SignalRule{"mule", "any", 90}).Validate() != nil || (SignalRule{"mule", "some", 90}).Validate() == nil || (SignalRule{"mule", "off", 0}).Validate() == nil || (SignalRule{"mule", "off", 366}).Validate() == nil {
		t.Error("a rule")
	}
}
