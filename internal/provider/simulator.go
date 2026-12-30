package provider

import "context"

// These amounts, in kobo, make the simulated bank behave badly. Every other amount succeeds at once.
const (
	AmountRefused       = 10_101 // ₦101.01: refused
	AmountLateSuccess   = 10_202 // ₦102.02: no answer at first, then succeeded
	AmountLateFailure   = 10_303 // ₦103.03: no answer at first, then refused
	AmountNeverAnswered = 10_404 // ₦104.04: never an answer
	AmountKept          = 10_505 // ₦105.05: paid out, but the bank of the recipient does not give it back
)

// Simulator is the sandbox's bank. It moves no money, reaches no network and remembers nothing: the amount decides.
// Code is its name in the list of providers; there are two, so that one can stand in for the other.
type Simulator struct {
	Code string
	// Secrets are what it signs its messages with, the newest first. Without one, no message is believed.
	Secrets []string
}

// Standby is the second test bank.
const Standby = "standby"

func (s Simulator) Execute(_ context.Context, r Request) (Evidence, error) {
	if r.Capability == Return && r.AmountMinor == AmountKept {
		return s.answer(r, Failed), nil
	}
	switch r.AmountMinor {
	case AmountRefused:
		return s.answer(r, Failed), nil
	case AmountLateSuccess, AmountLateFailure, AmountNeverAnswered:
		return s.answer(r, Unknown), nil
	}
	return s.answer(r, Succeeded), nil
}

func (s Simulator) Verify(_ context.Context, r Request) (Evidence, error) {
	if r.Capability == Return && r.AmountMinor == AmountKept {
		return s.answer(r, Failed), nil
	}
	switch r.AmountMinor {
	case AmountRefused, AmountLateFailure:
		return s.answer(r, Failed), nil
	case AmountNeverAnswered:
		return s.answer(r, Unknown), nil
	}
	return s.answer(r, Succeeded), nil
}

func (s Simulator) signed(key string, o Outcome) Evidence {
	if s.Code == Standby {
		return Evidence{Provider: Standby, Reference: "SBY-" + key, Outcome: o}
	}
	return Evidence{Provider: "simulator", Reference: "SIM-" + key, Outcome: o}
}
func (s Simulator) answer(r Request, o Outcome) Evidence {
	e := s.signed(r.IdempotencyKey, o)
	if o == Failed {
		e.Reason = "The simulated bank refused it"
	}
	return e
}
