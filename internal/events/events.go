// Package events defines broker-independent durable event identity.
// The initial implementation uses transactional River enqueueing; a future MSK adapter is an implementation detail.
package events

type Event struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Mode        string `json:"mode"`
	Type        string `json:"type"`
	AggregateID string `json:"aggregate_id"`
	Version     int    `json:"version"`
}
