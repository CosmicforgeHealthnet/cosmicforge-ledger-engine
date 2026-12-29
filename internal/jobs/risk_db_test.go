package jobs_test

import (
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// A held step holds its plan, nothing is sent meanwhile, and the decision of a person decides about the whole plan.
func TestAHeldStepHoldsItsPlan(t *testing.T) {
	for decision, ends := range map[string]string{"allow": "succeeded: done done", "stop": "undone: undone failed"} {
		t.Run(decision, func(t *testing.T) {
			w := newWorld(t)
			w.member("checker")
			m, limit := store.Merchants{Pool: w.admin}, int64(1000)
			if e := m.SetRiskRule(w.ctx, w.shop, financial.RiskRule{Kind: "transfer", ReviewOver: &limit}, "Test"); e != nil {
				t.Fatal(e)
			}
			to := w.recipient()
			testdb.Fund(t, w.admin, w.shop, 50_000)
			w.run()
			p := w.plan(w.member("maker"), financial.PlanStep{Type: "payout", RecipientID: to, AmountMinor: 900}, financial.PlanStep{Type: "payout", RecipientID: to, AmountMinor: 1100})
			var held string
			w.wait("the second step is held", func() bool {
				_, steps := w.look(p.ID)
				held = steps[1].IntentID
				return w.state(held).Hold == "in_review"
			})
			b := &bank{execute: says(provider.Succeeded, ""), verify: silent}
			if e := w.try(b, held); !waits(e) || b.executes != 0 {
				t.Fatal(e, b.executes)
			}
			if got, _ := w.look(p.ID); got != "running: done running" {
				t.Fatal(got)
			}
			if e := m.DecideRisk(w.ctx, w.shop, held, decision, "Ada", "ok"); e != nil {
				t.Fatal(e)
			}
			if e := w.try(b, held); e != nil || (b.executes == 1) != (decision == "allow") {
				t.Fatal(e, b.executes)
			}
			w.ends(p.ID, ends)
		})
	}
}
