package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("conflict")
var ErrForbidden = errors.New("forbidden")
var ErrPaymentNotFound = errors.New("payment not found")
var ErrPaymentNotRefundable = errors.New("payment is not refundable")
var ErrRefundExceedsPayment = errors.New("refunds exceed payment")

type Publisher interface {
	Publish(context.Context, pgx.Tx, events.Event) error
}
type Financial struct {
	Pool      *pgxpool.Pool
	Publisher Publisher
}

func Actor(p identity.Principal) string {
	v := sha256.Sum256([]byte(p.Issuer + "\x00" + p.Subject))
	return hex.EncodeToString(v[:])
}
func isUnique(e error) bool { var pg *pgconn.PgError; return errors.As(e, &pg) && pg.Code == "23505" }

const columns = "id::text,kind,amount_minor,currency,reference,state,created_by,created_at,mode,coalesce(payment_id::text,'')"

func scan(row pgx.Row) (financial.Intent, error) {
	var i financial.Intent
	var at time.Time
	e := row.Scan(&i.ID, &i.Kind, &i.AmountMinor, &i.Currency, &i.Reference, &i.State, &i.CreatedBy, &at, &i.Mode, &i.PaymentID)
	i.CreatedAt = at.UTC().Format(time.RFC3339Nano)
	if errors.Is(e, pgx.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, e
}
func get(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (financial.Intent, error) {
	q := "select " + columns + " from cufs.intents where tenant_id=$1 and mode='sandbox' and id=$2"
	if lock {
		q += " for update"
	}
	return scan(tx.QueryRow(ctx, q, tenant, id))
}

// checkRefund requires a confirmed payment with enough left to refund. Pending and approved
// refunds both count. The row lock makes concurrent refunds of one payment take turns, and the
// sum must stay a separate statement so that it sees refunds committed while waiting.
func checkRefund(ctx context.Context, tx pgx.Tx, tenant string, in financial.CreateIntent) error {
	pay, e := get(ctx, tx, tenant, in.PaymentID, true)
	if errors.Is(e, ErrNotFound) {
		return ErrPaymentNotFound
	}
	if e != nil {
		return e
	}
	if pay.Kind != "payment" || pay.State != "sandbox_confirmed" || pay.Currency != in.Currency {
		return ErrPaymentNotRefundable
	}
	var reserved int64
	if e = tx.QueryRow(ctx, `select coalesce(sum(amount_minor),0)::bigint from cufs.intents
    where tenant_id=$1 and mode='sandbox' and payment_id=$2 and state in ('approval_pending','approved')`, tenant, in.PaymentID).Scan(&reserved); e != nil {
		return e
	}
	if in.AmountMinor > pay.AmountMinor-reserved {
		return ErrRefundExceedsPayment
	}
	return nil
}
func (f Financial) event(ctx context.Context, tx pgx.Tx, p identity.Principal, typ, id string) error {
	if _, e := tx.Exec(ctx, `insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) values($1,'sandbox',$2,$3,$4)`, p.TenantID, Actor(p), typ, id); e != nil {
		return e
	}
	return f.Publisher.Publish(ctx, tx, events.Event{TenantID: p.TenantID, Mode: "sandbox", Type: typ, AggregateID: id, Version: 1})
}
func (f Financial) Create(ctx context.Context, p identity.Principal, in financial.CreateIntent, key string) (out financial.Intent, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	if err := in.Validate(); err != nil {
		return out, false, err
	}
	data, _ := json.Marshal(in)
	h := sha256.Sum256(data)
	hash := hex.EncodeToString(h[:])
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, `insert into cufs.idempotency(tenant_id,mode,actor,operation,key,request_hash,resource_id)
    values($1,'sandbox',$2,'create_intent',$3,$4,gen_random_uuid()) on conflict do nothing returning resource_id::text`, p.TenantID, Actor(p), key, hash).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			var old string
			if e = tx.QueryRow(ctx, `select request_hash,resource_id::text from cufs.idempotency where tenant_id=$1 and mode='sandbox' and actor=$2 and operation='create_intent' and key=$3`, p.TenantID, Actor(p), key).Scan(&old, &id); e != nil {
				return e
			}
			if old != hash {
				return ErrConflict
			}
			out, e = get(ctx, tx, p.TenantID, id, false)
			replay = true
			return e
		}
		if e != nil {
			return e
		}
		if in.Kind == "refund" {
			if e = checkRefund(ctx, tx, p.TenantID, in); e != nil {
				return e
			}
		}
		out, e = scan(tx.QueryRow(ctx, `insert into cufs.intents(tenant_id,mode,id,kind,amount_minor,currency,reference,state,created_by,payment_id)
    values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,nullif($9,'')::uuid) returning `+columns, p.TenantID, id, in.Kind, in.AmountMinor, in.Currency, in.Reference, financial.InitialState(in.Kind), Actor(p), in.PaymentID))
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		return f.event(ctx, tx, p, "intent.created", id)
	})
	return
}
func (f Financial) Get(ctx context.Context, p identity.Principal, id string) (out financial.Intent, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { var x error; out, x = get(ctx, tx, p.TenantID, id, false); return x })
	return
}
func (f Financial) List(ctx context.Context, p identity.Principal, limit, offset int) (out []financial.Intent, e error) {
	out = []financial.Intent{}
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "select "+columns+" from cufs.intents where tenant_id=$1 and mode='sandbox' order by created_at desc,id desc limit $2 offset $3", p.TenantID, limit, offset)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			i, e := scan(rows)
			if e != nil {
				return e
			}
			out = append(out, i)
		}
		return rows.Err()
	})
	return
}
func (f Financial) Decide(ctx context.Context, p identity.Principal, id, decision, reason string) (out financial.Intent, e error) {
	if !p.Allows("approve") {
		return out, ErrForbidden
	}
	if decision != "approved" && decision != "rejected" {
		return out, ErrConflict
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		i, e := get(ctx, tx, p.TenantID, id, true)
		if e != nil {
			return e
		}
		if i.CreatedBy == Actor(p) {
			return ErrForbidden
		}
		if i.State == decision {
			var checker, oldReason string
			if e = tx.QueryRow(ctx, `select checker,reason from cufs.approvals where tenant_id=$1 and mode='sandbox' and intent_id=$2`, p.TenantID, id).Scan(&checker, &oldReason); e != nil {
				return e
			}
			if checker != Actor(p) || oldReason != reason {
				return ErrConflict
			}
			out = i
			return nil
		}
		// Refunds requested before payments were linked cannot be checked, only rejected.
		if decision == "approved" && i.Kind == "refund" && i.PaymentID == "" {
			return ErrPaymentNotRefundable
		}
		if !financial.CanDecide(i.State, i.CreatedBy, Actor(p)) {
			return ErrConflict
		}
		_, e = tx.Exec(ctx, `insert into cufs.approvals(tenant_id,mode,intent_id,maker,checker,decision,reason) values($1,'sandbox',$2,$3,$4,$5,$6)`, p.TenantID, id, i.CreatedBy, Actor(p), decision, reason)
		if e != nil {
			return e
		}
		out, e = scan(tx.QueryRow(ctx, "update cufs.intents set state=$3,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 returning "+columns, p.TenantID, id, decision))
		if e != nil {
			return e
		}
		return f.event(ctx, tx, p, "intent."+decision, id)
	})
	return
}

// ConfirmSandbox deliberately cannot act on live money or send a provider request.
func (f Financial) ConfirmSandbox(ctx context.Context, p identity.Principal, id string) (out financial.Intent, e error) {
	if !p.Allows("simulate") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		i, e := get(ctx, tx, p.TenantID, id, true)
		if e != nil {
			return e
		}
		if i.State == "sandbox_confirmed" {
			out = i
			return nil
		}
		if i.Kind != "payment" || i.State != "created" {
			return ErrConflict
		}
		_, e = tx.Exec(ctx, `insert into cufs.ledger_accounts(tenant_id,mode,code,currency,normal_side)
   values($1,'sandbox','SIM_CLEARING','NGN','debit'),($1,'sandbox','SIM_MERCHANT_PAYABLE','NGN','credit') on conflict do nothing`, p.TenantID)
		if e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type)
   select $1,'sandbox',$2,d.id,c.id,$3,'NGN','sandbox_simulation' from cufs.ledger_accounts d cross join cufs.ledger_accounts c
   where d.tenant_id=$1 and d.mode='sandbox' and d.code='SIM_CLEARING' and c.tenant_id=$1 and c.mode='sandbox' and c.code='SIM_MERCHANT_PAYABLE'`, p.TenantID, id, i.AmountMinor)
		if e != nil {
			return e
		}
		out, e = scan(tx.QueryRow(ctx, "update cufs.intents set state='sandbox_confirmed',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 returning "+columns, p.TenantID, id))
		if e != nil {
			return e
		}
		return f.event(ctx, tx, p, "intent.sandbox_confirmed", id)
	})
	return
}

type Balance struct {
	Currency     string `json:"currency"`
	Mode         string `json:"mode"`
	PayableMinor string `json:"simulated_payable_minor"`
}

func (f Financial) Balance(ctx context.Context, p identity.Principal) (b Balance, e error) {
	b = Balance{Currency: "NGN", Mode: "sandbox"}
	if !p.Allows("read") {
		return b, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select coalesce(sum(j.amount_minor),0)::text from cufs.journal j join cufs.ledger_accounts a on (a.tenant_id,a.mode,a.id)=(j.tenant_id,j.mode,j.credit_account)
  where j.tenant_id=$1 and j.mode='sandbox' and a.code='SIM_MERCHANT_PAYABLE'`, p.TenantID).Scan(&b.PayableMinor)
	})
	return
}
