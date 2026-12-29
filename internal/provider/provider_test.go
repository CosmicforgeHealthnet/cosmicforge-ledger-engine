package provider

import (
	"context"
	"testing"
)

func TestSimulator(t *testing.T) {
	for amount, want := range map[int64][2]Outcome{
		400_000: {Succeeded, Succeeded}, AmountRefused: {Failed, Failed}, AmountLateSuccess: {Unknown, Succeeded},
		AmountLateFailure: {Unknown, Failed}, AmountNeverAnswered: {Unknown, Unknown},
	} {
		r := Request{IdempotencyKey: "one", AmountMinor: amount}
		sent, e1 := Simulator{}.Execute(context.Background(), r)
		asked, e2 := Simulator{}.Verify(context.Background(), r)
		if e1 != nil || e2 != nil || sent.Outcome != want[0] || asked.Outcome != want[1] || sent.Reference != asked.Reference {
			t.Errorf("%d: %+v %+v", amount, sent, asked)
		}
		if asked.Final() != (want[1] != Unknown) || (asked.Outcome == Failed) != (asked.Reason != "") {
			t.Errorf("%d: %+v", amount, asked)
		}
	}
}

func TestSomeMoneyDoesNotComeBack(t *testing.T) {
	paid, back := Request{Capability: "transfer", AmountMinor: AmountKept}, Request{Capability: Return, AmountMinor: AmountKept}
	for r, want := range map[Request]Outcome{paid: Succeeded, back: Failed, {Capability: Return, AmountMinor: 5}: Succeeded} {
		sent, _ := Simulator{}.Execute(context.Background(), r)
		asked, _ := Simulator{}.Verify(context.Background(), r)
		if sent.Outcome != want || asked.Outcome != want {
			t.Errorf("%+v: %+v %+v", r, sent, asked)
		}
	}
}

func TestOnlyCompleteAnswersAreFinal(t *testing.T) {
	for _, e := range []Evidence{
		{}, {Provider: "p", Outcome: Succeeded}, {Reference: "r", Outcome: Succeeded}, {Outcome: Failed},
		{Provider: "p", Reference: "r", Outcome: Unknown}, {Provider: "p", Reference: "r", Outcome: NotFound}, {Provider: "p", Reference: "r", Outcome: "paid"},
	} {
		if e.Final() {
			t.Errorf("%+v", e)
		}
	}
}

func TestDisabled(t *testing.T) {
	if _, e := (Disabled{}).Execute(context.Background(), Request{}); e != ErrDisabled {
		t.Fatal(e)
	}
	if _, e := (Disabled{}).Verify(context.Background(), Request{}); e != ErrDisabled {
		t.Fatal(e)
	}
}
