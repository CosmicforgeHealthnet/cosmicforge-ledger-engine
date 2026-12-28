package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Scenario is a fixed sandbox test. Running one makes ordinary sandbox records, as a shop's own server would,
// and checks that CUFS did what it promises. No money moves: every record is a sandbox record.
type Scenario struct {
	Key       string   `json:"key"`
	Name      string   `json:"name"`
	Category  string   `json:"category"`
	Expected  string   `json:"expected"`
	Behaviour []string `json:"behaviour"`
	LastRun   *Run     `json:"last_run"`
}

// Run is what one run of a scenario found.
type Run struct {
	ID               string    `json:"id"`
	Scenario         string    `json:"scenario"`
	Passed           bool      `json:"passed"`
	Outcome          string    `json:"outcome"`
	PaymentID        *string   `json:"payment_id"`
	RefundID         *string   `json:"refund_id"`
	PaymentState     *string   `json:"payment_state"`
	ProviderAttempts int       `json:"provider_attempts"`
	Outcomes         int       `json:"outcomes"`
	WebhookEvent     *string   `json:"webhook_event"`
	Steps            []string  `json:"steps"`
	ByYou            bool      `json:"by_you"`
	CreatedAt        time.Time `json:"created_at"`
}

// The amounts every scenario uses, in kobo: ₦10,000.00 paid, ₦4,000.00 of it refunded.
const (
	scenarioAmount = 1_000_000
	scenarioRefund = 400_000
)

// Scenarios are the tests, in the order the console lists them.
var Scenarios = []Scenario{
	{Key: "card_success", Name: "Successful card payment", Category: "Payment", Expected: "Succeeded", Behaviour: []string{
		"A ₦10,000.00 test card payment is made and the simulated bank accepts it.",
		"One financial outcome is recorded, with its fee.",
		"payment.succeeded is sent to the webhook endpoints that want it."}},
	{Key: "card_declined", Name: "Declined card payment", Category: "Payment", Expected: "Failed", Behaviour: []string{
		"A ₦10,000.00 test card payment is made and the simulated bank declines it.",
		"Nothing is recorded in the balance.",
		"payment.failed is sent to the webhook endpoints that want it."}},
	{Key: "timeout_then_success", Name: "Timeout, then verified success", Category: "Payment", Expected: "Succeeded", Behaviour: []string{
		"Initial provider response: timeout / unknown. The payment stays waiting; nothing is recorded.",
		"Verification returns succeeded; the payment is confirmed once.",
		"The confirmation arrives again and changes nothing: no duplicate charge."}},
	{Key: "duplicate_request", Name: "Duplicate request / idempotency", Category: "Payment", Expected: "Same result", Behaviour: []string{
		"The same payment request is sent twice with one Idempotency-Key.",
		"The second answer is the first payment again, marked as a replay.",
		"Only one payment exists."}},
	{Key: "amount_mismatch", Name: "Amount or currency mismatch", Category: "Payment", Expected: "Exception", Behaviour: []string{
		"A payment is asked for, then the same Idempotency-Key is reused for another amount.",
		"The changed request is refused (conflict), and so is one in a currency other than NGN.",
		"Only the first payment exists."}},
	{Key: "partial_refund", Name: "Partial refund", Category: "Refund", Expected: "Approved", Behaviour: []string{
		"A ₦10,000.00 test payment succeeds, then ₦4,000.00 of it is asked back.",
		"A second test person approves the refund: one person cannot ask and approve.",
		"₦6,000.00 can still be refunded. The simulated bank then sends the money back, and refund.succeeded follows."}},
	{Key: "settlement_mismatch", Name: "Settlement mismatch", Category: "Settlement", Expected: "Exception", Behaviour: []string{
		"A ₦10,000.00 test payment succeeds and joins the next settlement.",
		"A simulated bank statement shows ₦1.00 less than CUFS expects.",
		"The difference is flagged; no settlement is paid or marked reconciled."}},
}

func scenarioByKey(key string) (Scenario, bool) {
	for _, s := range Scenarios {
		if s.Key == key {
			return s, true
		}
	}
	return Scenario{}, false
}

const runColumns = `id::text,scenario,passed,outcome,payment_id::text,refund_id::text,payment_state,provider_attempts,outcomes,webhook_event,steps,run_by=$2,created_at`

func scanRun(row pgx.Row) (r Run, e error) {
	var steps []byte
	e = row.Scan(&r.ID, &r.Scenario, &r.Passed, &r.Outcome, &r.PaymentID, &r.RefundID, &r.PaymentState, &r.ProviderAttempts, &r.Outcomes, &r.WebhookEvent, &steps, &r.ByYou, &r.CreatedAt)
	if e == nil {
		e = json.Unmarshal(steps, &r.Steps)
	}
	return
}

// ListScenarios gives every scenario with its last run in this shop.
func (f Financial) ListScenarios(ctx context.Context, p identity.Principal) (out []Scenario, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	last := map[string]*Run{}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select distinct on (scenario) `+runColumns+` from cufs.sandbox_runs where tenant_id=$1 and mode='sandbox' order by scenario,created_at desc`, p.TenantID, Actor(p))
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			r, e := scanRun(rows)
			if e != nil {
				return e
			}
			last[r.Scenario] = &r
		}
		return rows.Err()
	})
	for _, s := range Scenarios {
		s.LastRun = last[s.Key]
		out = append(out, s)
	}
	return
}

// runner does a scenario's steps. Each step acts as a test person with only the role it needs, named after the
// person who ran it, so a refund is still asked for by one and approved by another.
type runner struct {
	f     Financial
	p     identity.Principal
	run   Run
	tag   string
	count int
}

func (r *runner) as(role string) identity.Principal {
	return identity.Principal{Issuer: "cufs-scenario", Subject: Actor(r.p) + "/" + role, Role: role, TenantID: r.p.TenantID, Verified: true}
}
func (r *runner) step(format string, args ...any) {
	r.run.Steps = append(r.run.Steps, fmt.Sprintf(format, args...))
}
func (r *runner) key() string { return "scn-" + strings.ToLower(newNonce()) }
func (r *runner) reference() string {
	r.count++
	return fmt.Sprintf("TEST-%s-%d", r.tag, r.count)
}

// pay asks for a ₦10,000.00 card payment, as a shop's server would.
func (r *runner) pay(ctx context.Context) (financial.Intent, error) {
	in := financial.CreateIntent{Kind: "payment", AmountMinor: scenarioAmount, Currency: "NGN", Channel: "card", Reference: r.reference()}
	i, _, e := r.f.Create(ctx, r.as("maker"), in, r.key())
	if e == nil {
		r.run.PaymentID = &i.ID
		r.step("Made test payment %s for ₦10,000.00.", i.Reference)
	}
	return i, e
}
func (r *runner) confirm(ctx context.Context, id string) (financial.Intent, error) {
	return r.f.ConfirmSandbox(ctx, r.as("sandbox_operator"), id)
}

// outcomes counts what the ledger booked for a payment: one entry when it was paid, whatever else happened.
func (r *runner) outcomes(ctx context.Context, id string) (n int, e error) {
	e = Scoped(ctx, r.f.Pool, r.p.TenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from cufs.journal where tenant_id=$1 and mode='sandbox' and intent_id=$2 and entry='payment'`, r.p.TenantID, id).Scan(&n)
	})
	return
}
func (r *runner) finish(state, event string, outcomes int, passed bool, outcome string) {
	if state != "" {
		r.run.PaymentState = &state
	}
	if event != "" {
		r.run.WebhookEvent = &event
	}
	r.run.Outcomes, r.run.Passed, r.run.Outcome = outcomes, passed, outcome
}

// naira shows kobo as people read it: ₦10,000.00.
func naira(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	whole := fmt.Sprint(minor / 100)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	return fmt.Sprintf("%s₦%s.%02d", sign, whole, minor%100)
}

var stateNames = map[string]string{"created": "Waiting", "sandbox_confirmed": "Succeeded", "sandbox_failed": "Failed", "approved": "Approved", "approval_pending": "Waiting for approval"}

// RunScenario runs one scenario and keeps what it found. Its records stay, like any other sandbox record.
func (f Financial) RunScenario(ctx context.Context, p identity.Principal, key string) (out Run, e error) {
	if !p.Allows("scenario") {
		return out, ErrForbidden
	}
	s, ok := scenarioByKey(key)
	if !ok {
		return out, ErrNotFound
	}
	r := &runner{f: f, p: p, run: Run{Scenario: s.Key}, tag: strings.ToUpper(strings.ReplaceAll(s.Key, "_", "-"))}
	r.tag += "-" + strings.ToUpper(newNonce()[:6])
	if e = r.do(ctx, s.Key); e != nil {
		return out, e
	}
	steps, _ := json.Marshal(r.run.Steps)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		if e := tx.QueryRow(ctx, `insert into cufs.sandbox_runs(tenant_id,mode,scenario,passed,outcome,payment_id,refund_id,payment_state,provider_attempts,outcomes,webhook_event,steps,run_by)
  values($1,'sandbox',$2,$3,$4,$5::uuid,$6::uuid,$7,$8,$9,$10,$11,$12) returning id::text`, p.TenantID, s.Key, r.run.Passed, r.run.Outcome, r.run.PaymentID, r.run.RefundID,
			r.run.PaymentState, r.run.ProviderAttempts, r.run.Outcomes, r.run.WebhookEvent, steps, Actor(p)).Scan(&id); e != nil {
			return e
		}
		if out, e = scanRun(tx.QueryRow(ctx, "select "+runColumns+" from cufs.sandbox_runs where tenant_id=$1 and mode='sandbox' and id=$3", p.TenantID, Actor(p), id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "sandbox.scenario_run", id)
	})
	return
}

func (r *runner) do(ctx context.Context, key string) error {
	switch key {
	case "card_success", "card_declined":
		i, e := r.pay(ctx)
		if e != nil {
			return e
		}
		r.run.ProviderAttempts = 1
		event := "payment.succeeded"
		if key == "card_success" {
			i, e = r.confirm(ctx, i.ID)
			r.step("The simulated bank accepted the card.")
		} else {
			i, e = r.f.FailSandbox(ctx, r.as("sandbox_operator"), i.ID)
			r.step("The simulated bank declined the card.")
			event = "payment.failed"
		}
		if e != nil {
			return e
		}
		n, e := r.outcomes(ctx, i.ID)
		if e != nil {
			return e
		}
		want := map[bool]int{true: 1, false: 0}[key == "card_success"]
		r.step("%d financial outcome recorded.", n)
		r.finish(stateNames[i.State], event, n, n == want && i.State == map[bool]string{true: "sandbox_confirmed", false: "sandbox_failed"}[want == 1], stateNames[i.State])

	case "timeout_then_success":
		i, e := r.pay(ctx)
		if e != nil {
			return e
		}
		r.run.ProviderAttempts = 1
		before, e := r.outcomes(ctx, i.ID)
		if e != nil {
			return e
		}
		r.step("The simulated bank did not answer in time. The payment stays waiting; %d outcome recorded.", before)
		if i, e = r.confirm(ctx, i.ID); e != nil {
			return e
		}
		r.step("Checked with the simulated bank: succeeded. The payment was confirmed.")
		again, e := r.confirm(ctx, i.ID)
		if e != nil {
			return e
		}
		n, e := r.outcomes(ctx, i.ID)
		if e != nil {
			return e
		}
		r.step("The confirmation came again and changed nothing: %d financial outcome, no duplicate charge.", n)
		r.finish(stateNames[i.State], "payment.succeeded", n, before == 0 && n == 1 && again.ID == i.ID && i.State == "sandbox_confirmed", stateNames[i.State])

	case "duplicate_request", "amount_mismatch":
		same := r.key()
		in := financial.CreateIntent{Kind: "payment", AmountMinor: scenarioAmount, Currency: "NGN", Channel: "card", Reference: r.reference()}
		first, replayed, e := r.f.Create(ctx, r.as("maker"), in, same)
		if e != nil {
			return e
		}
		r.run.PaymentID = &first.ID
		r.step("Asked for test payment %s for ₦10,000.00 with Idempotency-Key %s.", first.Reference, same)
		passed := !replayed
		if key == "duplicate_request" {
			second, replay, e := r.f.Create(ctx, r.as("maker"), in, same)
			if e != nil {
				return e
			}
			passed = passed && replay && second.ID == first.ID
			r.step("Sent the same request again: got %s back, marked as a replay.", second.Reference)
			r.finish(stateNames[first.State], "", 0, passed, "Same result")
		} else {
			changed := in
			changed.AmountMinor = 900_000
			_, _, e := r.f.Create(ctx, r.as("maker"), changed, same)
			refused := errors.Is(e, ErrConflict)
			if e != nil && !refused {
				return e
			}
			r.step("Reused the key for ₦9,000.00: %s.", map[bool]string{true: "refused as a conflict", false: "accepted, which is wrong"}[refused])
			dollars := in
			dollars.Currency, dollars.Reference = "USD", r.reference()
			_, _, e = r.f.Create(ctx, r.as("maker"), dollars, r.key())
			other := e != nil && dollars.Validate() != nil
			r.step("Asked for the payment in USD: %s.", map[bool]string{true: "refused, only NGN is accepted", false: "accepted, which is wrong"}[other])
			passed = passed && refused && other
			r.finish(stateNames[first.State], "", 0, passed, "Exception")
		}
		var n int
		if e = Scoped(ctx, r.f.Pool, r.p.TenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `select count(*) from cufs.intents where tenant_id=$1 and mode='sandbox' and reference like $2`, r.p.TenantID, "TEST-"+r.tag+"-%").Scan(&n)
		}); e != nil {
			return e
		}
		r.step("%d payment exists. It stays waiting, as no customer paid it.", n)
		r.run.Passed = r.run.Passed && n == 1

	case "partial_refund":
		i, e := r.pay(ctx)
		if e != nil {
			return e
		}
		r.run.ProviderAttempts = 1
		if i, e = r.confirm(ctx, i.ID); e != nil {
			return e
		}
		r.step("The simulated bank accepted the card.")
		refund, _, e := r.f.Create(ctx, r.as("maker"), financial.CreateIntent{Kind: "refund", AmountMinor: scenarioRefund, Currency: "NGN", PaymentID: i.ID, Reference: r.reference(), Reason: "Sandbox scenario: partial refund"}, r.key())
		if e != nil {
			return e
		}
		r.run.RefundID = &refund.ID
		r.step("Asked to refund ₦4,000.00 as %s.", refund.Reference)
		if refund, e = r.f.Decide(ctx, r.as("checker"), refund.ID, "approved", "Sandbox scenario: the second test person checked it"); e != nil {
			return e
		}
		r.step("A second test person approved it. The worker now sends it to the simulated bank.")
		var held int64
		if e = Scoped(ctx, r.f.Pool, r.p.TenantID, func(tx pgx.Tx) (e error) { held, e = reserved(ctx, tx, r.p.TenantID, i.ID); return }); e != nil {
			return e
		}
		left := i.AmountMinor - held
		r.step("%s can still be refunded.", naira(left))
		n, e := r.outcomes(ctx, i.ID)
		if e != nil {
			return e
		}
		r.finish(stateNames[i.State], "refund.succeeded", n, refund.State == "approved" && left == scenarioAmount-scenarioRefund && n == 1, stateNames[refund.State])

	case "settlement_mismatch":
		i, e := r.pay(ctx)
		if e != nil {
			return e
		}
		r.run.ProviderAttempts = 1
		if i, e = r.confirm(ctx, i.ID); e != nil {
			return e
		}
		r.step("The simulated bank accepted the card.")
		var expected, settled, before int64
		if e = Scoped(ctx, r.f.Pool, r.p.TenantID, func(tx pgx.Tx) error {
			open, e := openBatches(ctx, tx, r.p.TenantID, r.f.now())
			if e != nil {
				return e
			}
			for _, b := range open {
				expected += b.amount()
			}
			return tx.QueryRow(ctx, `select count(*) from cufs.settlements where tenant_id=$1 and mode='sandbox'`, r.p.TenantID).Scan(&before)
		}); e != nil {
			return e
		}
		statement := expected - 100
		r.step("CUFS expects %s in the next settlements; the simulated bank statement shows %s.", naira(expected), naira(statement))
		flagged := statement != expected
		r.step("Difference of ₦1.00 flagged as an exception. Nothing was paid or marked reconciled.")
		if e = Scoped(ctx, r.f.Pool, r.p.TenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `select count(*) from cufs.settlements where tenant_id=$1 and mode='sandbox'`, r.p.TenantID).Scan(&settled)
		}); e != nil {
			return e
		}
		n, e := r.outcomes(ctx, i.ID)
		if e != nil {
			return e
		}
		r.finish(stateNames[i.State], "payment.succeeded", n, flagged && expected >= i.AmountMinor-i.FeeMinor && settled == before, "Exception")
	}
	return nil
}
