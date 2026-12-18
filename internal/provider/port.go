// Package provider defines the only allowed boundary to regulated execution.
package provider

import (
	"context"
	"errors"
)

var ErrDisabled = errors.New("regulated execution is disabled in this release")

type Request struct {
	IntentID, LegID, IdempotencyKey, Capability, Currency string
	AmountMinor                                           int64
}
type Evidence struct{ Provider, ProviderReference, Status, EvidenceReference string }
type Adapter interface {
	Execute(context.Context, Request) (Evidence, error)
	Verify(context.Context, string) (Evidence, error)
}
type Disabled struct{}

func (Disabled) Execute(context.Context, Request) (Evidence, error) { return Evidence{}, ErrDisabled }
func (Disabled) Verify(context.Context, string) (Evidence, error)   { return Evidence{}, ErrDisabled }
