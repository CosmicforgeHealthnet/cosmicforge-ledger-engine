// Package provider is the only way from CUFS to whoever carries out a refund, transfer or settlement. The rest of CUFS knows
// nothing about a particular bank: another Adapter can take over without a change to the ledger or the worker.
package provider

import (
	"context"
	"errors"
)

// Outcome is what a provider knows about a request.
type Outcome string

const (
	// Unknown means that nobody can tell yet: no answer, or still busy. The money stays held.
	Unknown Outcome = "unknown"
	// NotFound means that the provider never received the request, so it is safe to send it again.
	NotFound  Outcome = "not_found"
	Succeeded Outcome = "succeeded"
	Failed    Outcome = "failed"
)

// Return asks for the money of a payout that succeeded. The bank of the recipient may refuse.
const Return = "return"

// Settle pays a shop's own money to its bank account.
const Settle = "settlement"

var ErrDisabled = errors.New("regulated execution is disabled in this release")

// Request asks for one refund, transfer or settlement. The key is the same on every try, and a provider must act on it only once.
type Request struct {
	ShopID         string
	IntentID       string // or the settlement
	IdempotencyKey string
	Capability     string // refund, transfer, settlement or return
	Currency       string
	AmountMinor    int64
	PaymentID      string // the payment that a refund gives back
	RecipientID    string // who a payout goes to, or a return comes from
	BankAccountID  string // the shop's own account, for a settlement
	Returns        string // the provider's own reference of the payout that a return brings back
}

// Evidence is the provider's answer. Reference is its own name for the request; Reason says why it failed.
type Evidence struct {
	Provider  string
	Reference string
	Outcome   Outcome
	Reason    string
}

// Final says whether the answer can never change, and holds what must be written down with it.
func (e Evidence) Final() bool {
	return e.Provider != "" && (e.Outcome == Succeeded && e.Reference != "" || e.Outcome == Failed)
}

// Adapter carries out requests. An error means the same as Unknown: the request may or may not have arrived.
type Adapter interface {
	Execute(context.Context, Request) (Evidence, error)
	// Verify asks what became of a request that was sent before. It never moves money.
	Verify(context.Context, Request) (Evidence, error)
}

// Disabled stands where a real provider would be.
type Disabled struct{}

func (Disabled) Execute(context.Context, Request) (Evidence, error) { return Evidence{}, ErrDisabled }
func (Disabled) Verify(context.Context, Request) (Evidence, error)  { return Evidence{}, ErrDisabled }
