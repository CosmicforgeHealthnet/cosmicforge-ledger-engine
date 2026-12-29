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
type Simulator struct{}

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

func (Simulator) answer(r Request, o Outcome) Evidence {
	e := Evidence{Provider: "simulator", Reference: "SIM-" + r.IdempotencyKey, Outcome: o}
	if o == Failed {
		e.Reason = "The simulated bank refused it"
	}
	return e
}
