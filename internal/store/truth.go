package store

import (
	"context"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Truth is what is known about a payment, refund or transfer, with every part apart: a payment can have succeeded while its
// money is not available, settled or seen on a bank statement yet. All parts are read at one moment and none is worked out
// from another, so that each can be checked against its own records.
type Truth struct {
	IntentID string `json:"intent_id"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	// Outcome is open, succeeded or failed. WaitingFor says what is missing until nothing about it can change by itself any more.
	Outcome    string   `json:"outcome"`
	WaitingFor []string `json:"waiting_for"`

	Provider   ProviderTruth   `json:"provider"`
	Ledger     LedgerTruth     `json:"ledger"`
	Funds      FundsTruth      `json:"funds"`
	Settlement SettlementTruth `json:"settlement"`
	Bank       BankTruth       `json:"bank"`
	Returned   ReturnedTruth   `json:"returned"`
	Delivery   DeliveryTruth   `json:"delivery"`

	AsOf                      time.Time `json:"as_of"`
	ProcessingMode            string    `json:"processing_mode"`
	Source                    string    `json:"source"`
	AuthoritativeForLiveMoney bool      `json:"authoritative_for_live_money"`
	FinancialFinality         bool      `json:"financial_finality"`
}

// ProviderTruth is what the bank or payment company said, and nobody else.
type ProviderTruth struct {
	State      string     `json:"state"` // not_asked, waiting, asked, confirmed, refused or simulated
	Provider   *string    `json:"provider"`
	Reference  *string    `json:"reference"`
	Reason     *string    `json:"reason"`
	Received   *int64     `json:"received_minor"` // came in by bank transfer so far, with what was too much
	AskedAt    *time.Time `json:"asked_at"`
	AnsweredAt *time.Time `json:"answered_at"`
	// Conflicts are messages of the provider that do not fit what is written down. They change nothing; a person looks at them.
	Conflicts []string `json:"conflicts"`
}
type LedgerTruth struct {
	State   string        `json:"state"` // not_booked, booked or reversed
	Entries []LedgerProof `json:"entries"`
}

// LedgerProof is one entry in the books about it: its own, its fee, its splits, a lost dispute, and what reversed any of them.
type LedgerProof struct {
	EntryID     string    `json:"entry_id"`
	Kind        string    `json:"kind"`
	AmountMinor int64     `json:"amount_minor"`
	Reverses    *string   `json:"reverses"`
	BookedAt    time.Time `json:"booked_at"`
}
type FundsTruth struct {
	State string `json:"state"` // of a payment: none, later, available or paid_out; of a refund or transfer: held, sent, released or sent_back
	On    string `json:"available_on,omitempty"`
}
type SettlementTruth struct {
	State        string     `json:"state"` // none, waiting, processing, paid, reconciled or sent_back
	Due          string     `json:"due,omitempty"`
	SettlementID *string    `json:"settlement_id"`
	Reference    *string    `json:"reference"`
	PaidAt       *time.Time `json:"paid_at"`
	// sent_back: the bank returned it after it was paid. The money is in the balance again and goes out with the next settlement.
	// LastFailure is why an earlier try to pay out this money failed. It then waits for the next settlement.
	LastFailure *string `json:"last_failure"`
}

// BankTruth says whether the money of the main ledger entry was found on a bank statement.
type BankTruth struct {
	State       string  `json:"state"` // none, not_matched or matched
	StatementID *string `json:"statement_id"`
	Line        *int    `json:"line"`
	Day         *string `json:"day"`
}
type ReturnedTruth struct {
	RefundedMinor      int64  `json:"refunded_minor"`
	RefundPendingMinor int64  `json:"refund_pending_minor"`
	DisputedMinor      int64  `json:"disputed_minor"`
	DisputeID          string `json:"dispute_id,omitempty"`
	DisputeState       string `json:"dispute_state,omitempty"`
}

// DeliveryTruth is about telling the shop's server. It proves nothing about money.
type DeliveryTruth struct {
	State     string `json:"state"` // none, sending, delivered or failed
	Delivered int    `json:"delivered"`
	Sending   int    `json:"sending"`
	Failed    int    `json:"failed"`
}

// Truth reads every part of the status of one request at the same moment.
func (f Financial) Truth(ctx context.Context, p identity.Principal, id string) (out Truth, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Snapshot(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		i, e := get(ctx, tx, p.TenantID, id, false)
		if e != nil {
			return e
		}
		out = Truth{IntentID: i.ID, Kind: i.Kind, State: i.State, Outcome: outcome(i.State), ProcessingMode: "sandbox", Source: "CUFS sandbox state",
			Returned: ReturnedTruth{i.RefundedMinor, i.RefundPendingMinor, i.DisputedMinor, i.DisputeID, i.DisputeState}}
		for _, part := range []func(context.Context, pgx.Tx, string, financial.Intent) error{out.readProvider, out.readLedger, out.readSettlement, out.readDelivery} {
			if e = part(ctx, tx, p.TenantID, i); e != nil {
				return e
			}
		}
		out.funds(i, lagosDate(f.now()).Format(time.DateOnly))
		out.waiting(i)
		return tx.QueryRow(ctx, "select now()").Scan(&out.AsOf)
	})
	return out, e
}

func outcome(state string) string {
	switch state {
	case "sandbox_confirmed", financial.Succeeded:
		return "succeeded"
	case "sandbox_failed", financial.Rejected, financial.Failed:
		return "failed"
	}
	return "open"
}

func (t *Truth) readProvider(ctx context.Context, tx pgx.Tx, tenant string, i financial.Intent) error {
	x := &t.Provider
	var asked *string
	if e := tx.QueryRow(ctx, "select provider,state,reference,failure,asked_at,answered_at,received_minor,conflicts from cufs.provider_evidence($1,$2)", tenant, i.ID).
		Scan(&x.Provider, &asked, &x.Reference, &x.Reason, &x.AskedAt, &x.AnsweredAt, &x.Received, &x.Conflicts); e != nil {
		return e
	}
	if i.Kind == "payment" && t.Outcome == "succeeded" && asked != nil && *asked != "succeeded" {
		*x = ProviderTruth{Conflicts: x.Conflicts} // a card was refused, and then the money came in another way that no provider confirmed
		asked = nil
	}
	switch {
	case asked != nil:
		x.State = map[string]string{"waiting": "waiting", "open": "asked", "code": "asked", "succeeded": "confirmed", "failed": "refused", "moved": "waiting", "abandoned": "not_asked"}[*asked]
	case x.Received != nil: // an account got money: enough of it, or not yet
		if x.State = "waiting"; t.Outcome == "succeeded" {
			x.State = "confirmed"
		}
	case i.Kind == "payment" && t.Outcome != "open":
		x.State = "simulated" // somebody pressed a button in the sandbox
	default:
		x.State = "not_asked"
	}
	if i.Kind == "payment" || asked != nil {
		return nil
	}
	// Requests from before there was a list of providers, and those that CosmicForge Pay stopped itself: nobody was asked about those.
	rows, e := tx.Query(ctx, "select state,provider,provider_reference,failure,started_at,finished_at from cufs.executions where tenant_id=$1 and mode='sandbox' and intent_id=$2", tenant, i.ID)
	if e != nil {
		return e
	}
	var state string
	var provider, reference, failure *string
	var from time.Time
	var to *time.Time
	_, e = pgx.ForEachRow(rows, []any{&state, &provider, &reference, &failure, &from, &to}, func() error {
		x.Reason = failure
		if provider != nil && *provider == "cufs" {
			return nil
		}
		x.State = map[string]string{financial.Processing: "asked", financial.Succeeded: "confirmed", financial.Failed: "refused"}[state]
		x.Provider, x.Reference, x.AskedAt, x.AnsweredAt = provider, reference, &from, to
		return nil
	})
	return e
}

func (t *Truth) readLedger(ctx context.Context, tx pgx.Tx, tenant string, i financial.Intent) error {
	rows, e := tx.Query(ctx, `with own as (select j.id,j.entry as kind,j.amount_minor,j.created_at from cufs.journal j where j.tenant_id=$1 and j.mode='sandbox' and j.intent_id=$2
   union all select j.id,j.entry,j.amount_minor,j.created_at from cufs.disputes d join cufs.journal j on (j.tenant_id,j.mode,j.dispute_id)=(d.tenant_id,d.mode,d.id) where d.tenant_id=$1 and d.mode='sandbox' and d.payment_id=$2)
  select id::text,kind,amount_minor,null::text as reverses,created_at from own
  union all select p.id::text,p.kind,(select sum(l.amount_minor)::bigint from cufs.posting_lines l where (l.tenant_id,l.mode,l.posting_id)=(p.tenant_id,p.mode,p.id) and l.side='debit'),p.reverses::text,p.created_at
   from cufs.postings p where p.tenant_id=$1 and p.mode='sandbox' and (p.payment_id=$2 or p.reverses in (select id from own))
  order by 5,1`, tenant, i.ID)
	if e != nil {
		return e
	}
	if t.Ledger.Entries, e = pgx.AppendRows([]LedgerProof{}, rows, pgx.RowToStructByPos[LedgerProof]); e != nil {
		return e
	}
	t.Ledger.State, t.Bank.State = "not_booked", "none"
	main := ""
	for _, x := range t.Ledger.Entries {
		if x.Kind == i.Kind {
			main, t.Ledger.State, t.Bank.State = x.EntryID, "booked", "not_matched"
		}
	}
	if main == "" {
		return nil
	}
	for _, x := range t.Ledger.Entries {
		if x.Reverses != nil && *x.Reverses == main {
			t.Ledger.State = "reversed"
		}
	}
	rows, e = tx.Query(ctx, `select m.statement_id::text,m.line,l.day::text from cufs.bank_matches m join cufs.bank_lines l on (l.tenant_id,l.mode,l.statement_id,l.line)=(m.tenant_id,m.mode,m.statement_id,m.line)
  where m.tenant_id=$1 and m.mode='sandbox' and m.entry_id=$2`, tenant, main)
	if e != nil {
		return e
	}
	_, e = pgx.ForEachRow(rows, []any{&t.Bank.StatementID, &t.Bank.Line, &t.Bank.Day}, func() error { t.Bank.State = "matched"; return nil })
	return e
}

func (t *Truth) readSettlement(ctx context.Context, tx pgx.Tx, tenant string, i financial.Intent) error {
	x := &t.Settlement
	if x.State = "none"; i.Kind != "payment" || t.Outcome != "succeeded" {
		return nil
	}
	x.State, x.Due = "waiting", i.SettlesOn
	rows, e := tx.Query(ctx, `select s.id::text,s.reference,s.state,s.paid_at,s.failure,p.released_at is null,
   exists(select 1 from cufs.journal j join cufs.postings r on (r.tenant_id,r.mode,r.reverses)=(j.tenant_id,j.mode,j.id) where (j.tenant_id,j.mode,j.settlement_id)=(s.tenant_id,s.mode,s.id))
  from cufs.settlement_payments p join cufs.settlements s on (s.tenant_id,s.mode,s.id)=(p.tenant_id,p.mode,p.settlement_id)
  where p.tenant_id=$1 and p.mode='sandbox' and p.payment_id=$2 order by p.released_at nulls last`, tenant, i.ID)
	if e != nil {
		return e
	}
	var id, reference, state string
	var paid *time.Time
	var failure *string
	var current, back bool
	_, e = pgx.ForEachRow(rows, []any{&id, &reference, &state, &paid, &failure, &current, &back}, func() error {
		if !current {
			x.LastFailure = failure
			return nil
		}
		a, b := id, reference
		if x.State, x.SettlementID, x.Reference, x.PaidAt = state, &a, &b, paid; back {
			x.State = "sent_back"
		}
		return nil
	})
	return e
}

// readDelivery looks at the last try of every event at every endpoint, so that a later success replaces an earlier failure.
func (t *Truth) readDelivery(ctx context.Context, tx pgx.Tx, tenant string, i financial.Intent) error {
	x := &t.Delivery
	if e := tx.QueryRow(ctx, `select count(*) filter (where state='delivered'),count(*) filter (where state in ('pending','retrying')),count(*) filter (where state='failed') from (
  select distinct on (d.endpoint_id,d.payload->>'id') d.state from cufs.webhook_deliveries d where d.tenant_id=$1 and d.mode='sandbox'
   and (d.resource_id=$2 or d.resource_id in (select s.id from cufs.checkout_sessions s where s.tenant_id=$1 and s.mode='sandbox' and s.payment_id=$2))
  order by d.endpoint_id,d.payload->>'id',d.created_at desc) last`, tenant, i.ID).Scan(&x.Delivered, &x.Sending, &x.Failed); e != nil {
		return e
	}
	switch {
	case x.Failed > 0:
		x.State = "failed"
	case x.Sending > 0:
		x.State = "sending"
	case x.Delivered > 0:
		x.State = "delivered"
	default:
		x.State = "none"
	}
	return nil
}

func (t *Truth) funds(i financial.Intent, today string) {
	x := &t.Funds
	x.State = "none"
	if i.Kind != "payment" {
		switch {
		case t.Outcome == "open":
			x.State = "held"
		case t.Ledger.State == "reversed":
			x.State = "sent_back"
		case t.Outcome == "succeeded":
			x.State = "sent"
		default:
			x.State = "released"
		}
		return
	}
	if t.Outcome != "succeeded" || t.Ledger.State == "reversed" {
		return
	}
	x.On = i.SettlesOn
	switch {
	case t.Settlement.State == "paid" || t.Settlement.State == "reconciled":
		x.State = "paid_out"
	case i.SettlesOn > today:
		x.State = "later"
	default:
		x.State = "available"
	}
}

// waiting never looks at the delivery: telling a server is no evidence, and a server that is down changes nothing about money.
func (t *Truth) waiting(i financial.Intent) {
	add := func(missing bool, what string) {
		if missing {
			t.WaitingFor = append(t.WaitingFor, what)
		}
	}
	t.WaitingFor = []string{}
	add(i.State == "approval_pending", "approval")
	add(i.Hold != "", "review")
	add(t.Outcome == "open" && i.State != "approval_pending" && i.Hold == "", "provider")
	add(t.Settlement.State == "waiting" || t.Settlement.State == "processing", "settlement")
	add(t.Bank.State == "not_matched" && t.Ledger.State != "reversed", "bank_statement")
	add(i.RefundPendingMinor > 0, "refund")
	add(i.DisputeState != "" && i.DisputeState != "won" && i.DisputeState != "lost" && i.DisputeState != "withdrawn", "dispute")
	add(len(t.Provider.Conflicts) > 0, "investigation")
}
