package financial

import (
	"errors"
	"slices"
	"time"
)

var ErrInvalidAppEvent = errors.New("invalid app event")

// ValidOpaque accepts an app's own number for something: no spaces and no @, so names, notes and emails do not fit.
func ValidOpaque(s string) bool { return refPattern.MatchString(s) }

// PersonRoles are what a person can be in an app.
var PersonRoles = []string{"customer", "doctor", "driver", "fleet_owner", "agent", "vendor", "landlord"}

// ValidRoles accepts each role once, and at least one.
func ValidRoles(roles []string) bool {
	for i, r := range roles {
		if !slices.Contains(PersonRoles, r) || slices.Contains(roles[:i], r) {
			return false
		}
	}
	return len(roles) > 0
}

// AppEvent is what an app says happened, in the envelope that every CosmicForge app uses. There is deliberately no
// place for details: an unknown field is refused, so nothing about a person's health or journey can come along.
type AppEvent struct {
	ID            string    `json:"event_id"`
	Type          string    `json:"event_type"`
	SchemaVersion int       `json:"schema_version"`
	OccurredAt    time.Time `json:"occurred_at"`
	Producer      string    `json:"producer"`
	Tenant        string    `json:"tenant_ref"`
	Jurisdiction  string    `json:"jurisdiction"`
	// Actor is the person it is about, by the ID that CUFS gave the app for them.
	Actor *string `json:"actor_ref"`
	// Intent is the payment it belongs to.
	Intent *string `json:"intent_id"`
	// Leg is part of the envelope. Payments of apps have no legs yet, so it stays empty.
	Leg         *string `json:"leg_id"`
	Correlation *string `json:"correlation_id"`
	Causation   *string `json:"causation_id"`
	// EntityVersion counts what happened to one appointment, order or trip, so that a late event cannot undo a newer one.
	EntityVersion int `json:"entity_version"`
	Payload       struct {
		Reference string `json:"reference"`
	} `json:"payload"`
}

// Validate checks everything that does not need the database. A clock may be five minutes ahead.
func (v AppEvent) Validate(now time.Time) error {
	for _, id := range []*string{&v.ID, v.Actor, v.Intent, v.Correlation, v.Causation} {
		if id != nil && !ValidID(*id) {
			return ErrInvalidAppEvent
		}
	}
	if v.Type == "" || v.SchemaVersion < 1 || v.SchemaVersion > 1000 || v.EntityVersion < 1 || v.EntityVersion > 1_000_000 || v.Jurisdiction != "NG" ||
		v.Leg != nil || !ValidOpaque(v.Payload.Reference) || v.OccurredAt.Year() < 2020 || v.OccurredAt.After(now.Add(5*time.Minute)) {
		return ErrInvalidAppEvent
	}
	return nil
}
