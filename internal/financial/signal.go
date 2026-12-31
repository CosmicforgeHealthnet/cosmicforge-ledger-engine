package financial

import (
	"errors"
	"slices"
	"time"
)

var ErrInvalidSignal = errors.New("invalid fraud signal")

// Signal is what an app warns about: a person it knows, and one of a few fixed kinds. As with events there is deliberately
// no place for words: an unknown field is refused, so nothing about a person's health or journey can come along.
type Signal struct {
	ID        string    `json:"signal_id"`
	Person    string    `json:"person_id"`
	Kind      string    `json:"kind"`
	Strength  string    `json:"strength"`  // suspected or confirmed
	Reference *string   `json:"reference"` // the app's own number of its case
	SeenAt    time.Time `json:"seen_at"`
}

// Validate checks everything that does not need the database. A clock may be five minutes ahead.
func (v Signal) Validate(now time.Time) error {
	if !ValidID(v.ID) || !ValidID(v.Person) || v.Kind == "" || len(v.Kind) > 40 || !slices.Contains([]string{"suspected", "confirmed"}, v.Strength) ||
		(v.Reference != nil && !ValidOpaque(*v.Reference)) || v.SeenAt.Year() < 2020 || v.SeenAt.After(now.Add(5*time.Minute)) {
		return ErrInvalidSignal
	}
	return nil
}

// SignalEnd takes a signal back. It repeats the signal's ID, so that the signature fits this one only.
type SignalEnd struct {
	ID     string `json:"id"`
	Reason string `json:"reason"` // mistake or solved
}

func (v SignalEnd) Validate() error {
	if !ValidID(v.ID) || (v.Reason != "mistake" && v.Reason != "solved") {
		return ErrInvalidSignal
	}
	return nil
}

// SignalRule says when signals of one kind count, and how long a new one lasts. CosmicForge writes the rules.
type SignalRule struct {
	Kind   string `json:"kind"`
	ActsOn string `json:"acts_on"` // any; strong: confirmed, or two apps warn about the same person; off
	Days   int    `json:"days"`
}

func (r SignalRule) Validate() error {
	if !slices.Contains([]string{"any", "strong", "off"}, r.ActsOn) || r.Days < 1 || r.Days > 365 {
		return errors.New("a signal counts any, strong or off, and lasts 1 to 365 days")
	}
	return nil
}
