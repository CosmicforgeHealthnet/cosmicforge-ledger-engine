package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	ErrNotDisputable   = errors.New("payment cannot be disputed")
	ErrAlreadyDisputed = errors.New("payment was already disputed")
	ErrDisputeTooLarge = errors.New("dispute exceeds payment")
	ErrDisputeMoved    = errors.New("dispute is past this step")
	ErrDeadlinePassed  = errors.New("deadline passed")
	ErrNoEvidence      = errors.New("no evidence")
)

// MaxFile is the largest file of evidence, in bytes.
const MaxFile = 1_000_000

// responseDays is how long a shop has to answer in the sandbox. Real deadlines come from the card scheme or bank.
const responseDays = 7

// Dispute is a payment that a customer wants back through their bank. Its amount is held until it is closed.
type Dispute struct {
	ID          string     `json:"id"`
	PaymentID   string     `json:"payment_id"`
	Reference   string     `json:"payment_reference"`
	Amount      string     `json:"amount_minor"`
	Reason      string     `json:"reason"`
	State       string     `json:"state"` // evidence_required, submitted, under_review, won, lost or withdrawn
	RespondBy   string     `json:"respond_by"`
	Statement   string     `json:"statement"`
	Accepted    bool       `json:"accepted"` // lost, because the shop did not contest it
	OpenedAt    time.Time  `json:"opened_at"`
	SubmittedAt *time.Time `json:"submitted_at"`
	ClosedAt    *time.Time `json:"closed_at"`
	// Files has kind, name, type, size and uploaded_at of every file, without its content.
	Files json.RawMessage `json:"files"`
}
type DisputeFilter struct {
	Query, State, From, To string // From and To are about the deadline
	Limit, Offset          int
}
type NewDispute struct {
	PaymentID string `json:"payment_id"`
	Amount    int64  `json:"amount_minor"`
	Reason    string `json:"reason"`
}
type DisputeFile struct {
	Kind, Name, Type string
	Content          []byte
}

const (
	openDispute = "closed_at is null"
	dispute     = `select d.id::text,d.payment_id::text,p.reference,d.amount_minor::text,d.reason,d.state,d.respond_by::text,coalesce(d.statement,''),d.accepted_by is not null,d.opened_at,d.submitted_at,d.closed_at,
  coalesce((select jsonb_agg(jsonb_build_object('kind',f.kind,'name',f.name,'type',f.type,'size',octet_length(f.content),'uploaded_at',f.uploaded_at) order by f.kind) from cufs.dispute_files f
   where (f.tenant_id,f.mode,f.dispute_id)=(d.tenant_id,d.mode,d.id)),'[]') `
	fromDisputes = "from cufs.disputes d join cufs.intents p on (p.tenant_id,p.mode,p.id)=(d.tenant_id,d.mode,d.payment_id) where d.tenant_id=$1 and d.mode='sandbox'"
)

// Disputes gives one page, the open ones first, and how many match in total.
func (f Financial) Disputes(ctx context.Context, p identity.Principal, filter DisputeFilter) (out []Dispute, total int, e error) {
	out = []Dispute{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	// People search for what they see: DSP-1A2B3C4D is the start of the dispute's id, and PAY- of the payment's.
	query := strings.ToLower(filter.Query)
	number := strings.TrimPrefix(strings.TrimPrefix(query, "dsp-"), "pay-")
	const where = ` and ($2='' or d.state=$2) and ($3='' or d.respond_by>=nullif($3,'')::date) and ($4='' or d.respond_by<=nullif($4,'')::date)
   and ($5='' or strpos(lower(p.reference),$5)>0 or ($6<>'' and (starts_with(d.id::text,$6) or starts_with(d.payment_id::text,$6))))`
	args := []any{p.TenantID, filter.State, filter.From, filter.To, query, number}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) "+fromDisputes+where, args...).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, dispute+fromDisputes+where+" order by d.closed_at desc nulls first,d.respond_by,d.id limit $7 offset $8", append(args, filter.Limit, filter.Offset)...)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows(out, rows, pgx.RowToStructByPos[Dispute])
		return e
	})
	return
}
func getDispute(ctx context.Context, tx pgx.Tx, tenant, id string) (Dispute, error) {
	rows, e := tx.Query(ctx, dispute+fromDisputes+" and d.id=$2", tenant, id)
	if e != nil {
		return Dispute{}, e
	}
	out, e := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Dispute])
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return out, e
}
func (f Financial) Dispute(ctx context.Context, p identity.Principal, id string) (out Dispute, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var e error
		out, e = getDispute(ctx, tx, p.TenantID, id)
		return e
	})
	return
}

// OpenDispute pretends that the customer's bank disputes a confirmed payment.
func (f Financial) OpenDispute(ctx context.Context, p identity.Principal, in NewDispute) (out Dispute, e error) {
	if !p.Allows("simulate") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// It holds money, so it takes turns with payouts. The lock on the payment does the same for its refunds.
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		pay, e := get(ctx, tx, p.TenantID, in.PaymentID, true)
		if errors.Is(e, ErrNotFound) {
			return ErrPaymentNotFound
		}
		if e != nil {
			return e
		}
		if pay.Kind != "payment" || pay.State != "sandbox_confirmed" {
			return ErrNotDisputable
		}
		used, e := reserved(ctx, tx, p.TenantID, pay.ID)
		if e != nil {
			return e
		}
		var id string
		e = tx.QueryRow(ctx, `insert into cufs.disputes(tenant_id,mode,payment_id,amount_minor,reason,respond_by,opened_by) values($1,'sandbox',$2,$3,$4,$5,$6)
   on conflict on constraint disputes_once do nothing returning id::text`,
			p.TenantID, pay.ID, in.Amount, in.Reason, lagosDate(f.now()).AddDate(0, 0, responseDays), Actor(p)).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrAlreadyDisputed
		}
		if e != nil {
			return e
		}
		if in.Amount > pay.AmountMinor-used {
			return ErrDisputeTooLarge
		}
		if out, e = getDispute(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "dispute.opened", id)
	})
	return
}

// changeDispute does one step of a dispute that is in one of the given states, and gives what it became.
func (f Financial) changeDispute(ctx context.Context, p identity.Principal, grant, id, event string, states []string, work func(pgx.Tx, Dispute) error) (out Dispute, e error) {
	if !p.Allows(grant) {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, "select 1 from cufs.disputes where tenant_id=$1 and mode='sandbox' and id=$2 for update", p.TenantID, id); e != nil {
			return e
		}
		now, e := getDispute(ctx, tx, p.TenantID, id)
		if e != nil {
			return e
		}
		if !slices.Contains(states, now.State) {
			return ErrDisputeMoved
		}
		if e = work(tx, now); e != nil {
			return e
		}
		if out, e = getDispute(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, event, id)
	})
	return
}

var waiting = []string{"evidence_required"}

// inTime refuses evidence after the last day. That day itself still counts.
func (f Financial) inTime(d Dispute) error {
	if lagosDate(f.now()).Format(time.DateOnly) > d.RespondBy {
		return ErrDeadlinePassed
	}
	return nil
}

// WriteStatement keeps the shop's own words as a draft until the evidence is submitted.
func (f Financial) WriteStatement(ctx context.Context, p identity.Principal, id, statement string) (Dispute, error) {
	return f.changeDispute(ctx, p, "create", id, "dispute.evidence_added", waiting, func(tx pgx.Tx, d Dispute) error {
		if e := f.inTime(d); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, "update cufs.disputes set statement=$3 where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, statement)
		return e
	})
}

// AddEvidence keeps a file, instead of an earlier one of the same kind.
func (f Financial) AddEvidence(ctx context.Context, p identity.Principal, id string, file DisputeFile) (Dispute, error) {
	return f.changeDispute(ctx, p, "create", id, "dispute.evidence_added", waiting, func(tx pgx.Tx, d Dispute) error {
		if e := f.inTime(d); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, `insert into cufs.dispute_files(tenant_id,mode,dispute_id,kind,name,type,content,uploaded_by) values($1,'sandbox',$2,$3,$4,$5,$6,$7)
   on conflict(tenant_id,mode,dispute_id,kind) do update set name=excluded.name,type=excluded.type,content=excluded.content,uploaded_by=excluded.uploaded_by,uploaded_at=now()`,
			p.TenantID, id, file.Kind, file.Name, file.Type, file.Content, Actor(p))
		return e
	})
}

// Evidence gives one file with its content.
func (f Financial) Evidence(ctx context.Context, p identity.Principal, id, kind string) (out DisputeFile, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	out.Kind = kind
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx, "select name,type,content from cufs.dispute_files where tenant_id=$1 and mode='sandbox' and dispute_id=$2 and kind=$3", p.TenantID, id, kind).Scan(&out.Name, &out.Type, &out.Content)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return e
	})
	return
}

// SubmitDispute gives the evidence to the bank. It cannot be changed after that.
func (f Financial) SubmitDispute(ctx context.Context, p identity.Principal, id string) (Dispute, error) {
	return f.changeDispute(ctx, p, "create", id, "dispute.submitted", waiting, func(tx pgx.Tx, d Dispute) error {
		if e := f.inTime(d); e != nil {
			return e
		}
		if d.Statement == "" && string(d.Files) == "[]" {
			return ErrNoEvidence
		}
		_, e := tx.Exec(ctx, "update cufs.disputes set state='submitted',submitted_by=$3,submitted_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, Actor(p))
		return e
	})
}

// AcceptDispute gives the customer their money back without contesting it.
func (f Financial) AcceptDispute(ctx context.Context, p identity.Principal, id string) (Dispute, error) {
	return f.changeDispute(ctx, p, "approve", id, "dispute.accepted", waiting, func(tx pgx.Tx, _ Dispute) error {
		if _, e := tx.Exec(ctx, "update cufs.disputes set state='lost',accepted_by=$3,closed_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, Actor(p)); e != nil {
			return e
		}
		return takeDisputed(ctx, tx, p.TenantID, id)
	})
}

// outcomes says from which states the bank can come to each decision.
var outcomes = map[string][]string{
	"under_review": {"submitted"},
	"won":          {"submitted", "under_review"},
	"lost":         {"evidence_required", "submitted", "under_review"},
	"withdrawn":    {"evidence_required", "submitted", "under_review"},
}

func ValidOutcome(v string) bool { return outcomes[v] != nil }

// DecideDispute pretends that the bank looks at the dispute or decides it.
func (f Financial) DecideDispute(ctx context.Context, p identity.Principal, id, outcome string) (Dispute, error) {
	return f.changeDispute(ctx, p, "simulate", id, "dispute."+outcome, outcomes[outcome], func(tx pgx.Tx, _ Dispute) error {
		if _, e := tx.Exec(ctx, "update cufs.disputes set state=$3,closed_at=case when $3='under_review' then null else now() end where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, outcome); e != nil || outcome != "lost" {
			return e
		}
		return takeDisputed(ctx, tx, p.TenantID, id)
	})
}

// takeDisputed records that a lost dispute took its amount from the merchant.
func takeDisputed(ctx context.Context, tx pgx.Tx, tenant, id string) error {
	_, e := tx.Exec(ctx, `insert into cufs.journal(tenant_id,mode,dispute_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
   select $1,'sandbox',x.id,d.id,c.id,x.amount_minor,'NGN','sandbox_simulation','dispute' from cufs.disputes x cross join cufs.ledger_accounts d cross join cufs.ledger_accounts c
   where x.tenant_id=$1 and x.mode='sandbox' and x.id=$2 and d.tenant_id=$1 and d.mode='sandbox' and d.code='SIM_MERCHANT_PAYABLE' and c.tenant_id=$1 and c.mode='sandbox' and c.code='SIM_CLEARING'`, tenant, id)
	return e
}
