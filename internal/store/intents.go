package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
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
	// MainKey is for webhook secrets and checkout links.
	MainKey secondstep.Key
	// Now is the clock. Tests change it, because money becomes available only on a later day.
	Now func() time.Time
	// Providers take payments and look up accounts; nil means the test banks, the only ones there are.
	Providers []provider.Provider
	// QueueMessage lets the worker handle what a provider told us, in the same transaction that saves it.
	QueueMessage func(ctx context.Context, tx pgx.Tx, id string) error
}

func (f Financial) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func Actor(p identity.Principal) string {
	v := sha256.Sum256([]byte(p.Issuer + "\x00" + p.Subject))
	return hex.EncodeToString(v[:])
}
func isUnique(e error) bool { var pg *pgconn.PgError; return errors.As(e, &pg) && pg.Code == "23505" }
func isMissing(e error) bool {
	var pg *pgconn.PgError
	return errors.As(e, &pg) && pg.Code == "23503"
}

type Intent = financial.Intent

// intentEmail is the email of the payment's own checkout, else the customer's corrected one, else of their latest checkout that has one.
const intentEmail = `coalesce((select cs.customer_email from cufs.checkout_sessions cs
   where (cs.tenant_id,cs.mode,cs.payment_id)=(intents.tenant_id,intents.mode,coalesce(intents.payment_id,intents.id))),
 (select cu.email from cufs.customers cu where (cu.tenant_id,cu.mode,cu.id)=(intents.tenant_id,intents.mode,intents.customer_id)),
 (select c.customer_email from cufs.checkout_sessions c join cufs.intents ci on (ci.tenant_id,ci.mode,ci.id)=(c.tenant_id,c.mode,c.payment_id)
   where c.tenant_id=intents.tenant_id and c.mode=intents.mode and intents.customer_id is not null and ci.customer_id=intents.customer_id
   and c.customer_email is not null order by c.created_at desc,c.id desc limit 1),'')`

// held are the states in which a refund or transfer keeps money back; taken also counts a refund that was given back.
const (
	held  = "('approval_pending','approved','processing')"
	taken = "('approval_pending','approved','processing','succeeded')"
)

const (
	ofPayment = "from cufs.intents r where r.tenant_id=intents.tenant_id and r.mode=intents.mode and r.payment_id=intents.id and intents.kind='payment' and r.state in "
	ofDispute = "from cufs.disputes ds where (ds.tenant_id,ds.mode,ds.payment_id)=(intents.tenant_id,intents.mode,intents.id)"
	columns   = `intents.id::text,intents.kind,intents.amount_minor,intents.currency,intents.reference,intents.state,intents.created_by,intents.created_at,intents.mode,
 coalesce(intents.payment_id::text,''),intents.updated_at,
 coalesce((select p.amount_minor from cufs.intents p where (p.tenant_id,p.mode,p.id)=(intents.tenant_id,intents.mode,intents.payment_id)),0),
 coalesce(intents.application_id::text,''),coalesce((select a.name from cufs.applications a where (a.tenant_id,a.mode,a.id)=(intents.tenant_id,intents.mode,intents.application_id)),''),
 coalesce(intents.customer_id::text,''),coalesce((select c.reference from cufs.customers c where (c.tenant_id,c.mode,c.id)=(intents.tenant_id,intents.mode,intents.customer_id)),''),
 coalesce(intents.channel,''),coalesce(intents.reason,''),
 coalesce((select v.reason from cufs.approvals v where (v.tenant_id,v.mode,v.intent_id)=(intents.tenant_id,intents.mode,intents.id)),''),
 (select coalesce(sum(r.amount_minor),0)::bigint ` + ofPayment + `('succeeded')),(select coalesce(sum(r.amount_minor),0)::bigint ` + ofPayment + held + `),
 coalesce((select x.failure from cufs.executions x where (x.tenant_id,x.mode,x.intent_id)=(intents.tenant_id,intents.mode,intents.id)),''),
 coalesce(intents.fee_minor,0),coalesce(intents.tariff,''),
 coalesce((select s.reference from cufs.settled_payments sp join cufs.settlements s on (s.tenant_id,s.mode,s.id)=(sp.tenant_id,sp.mode,sp.settlement_id) and s.state<>'processing'
  where (sp.tenant_id,sp.mode,sp.payment_id)=(intents.tenant_id,intents.mode,intents.id)),''),
 coalesce((select ds.id::text ` + ofDispute + `),''),coalesce((select ds.state ` + ofDispute + `),''),coalesce((select ds.amount_minor ` + ofDispute + ` and ds.state not in ('won','withdrawn')),0),
 coalesce(intents.recipient_id::text,''),(select jsonb_build_array(rc.reference,rc.bank_code,rc.bank,rc.holder,rc.last4,rc.state) from cufs.recipients rc
  where (rc.tenant_id,rc.mode,rc.id)=(intents.tenant_id,intents.mode,intents.recipient_id)),coalesce(intents.card_id::text,''),` + intentEmail
)

// intentColumns is every column of an intent.
var intentColumns = columns + ",intents.from_shares,case intents.kind when 'payment' then " + shared("intents", "id") + ` else 0 end,(select array[c.state,to_char(c.wait_until at time zone 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"')] from cufs.risk_checks c
  where (c.tenant_id,c.mode,c.intent_id)=(intents.tenant_id,intents.mode,intents.id) and c.state<>'allowed' and intents.state='approved'),
 (select array[b.id::text,to_char(b.send_at at time zone 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"')] from cufs.payout_batch_items s join cufs.payout_batches b on (b.tenant_id,b.mode,b.id)=(s.tenant_id,s.mode,s.batch_id)
  where (s.tenant_id,s.mode,s.intent_id)=(intents.tenant_id,intents.mode,intents.id)),
 array[to_char(intents.expires_at at time zone 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"'),(select c.intent_id::text from cufs.request_closings c where (c.tenant_id,c.mode,c.replaced_by)=(intents.tenant_id,intents.mode,intents.id))]
  ||(select array[c.kind,c.reason,c.replaced_by::text] from cufs.request_closings c where (c.tenant_id,c.mode,c.intent_id)=(intents.tenant_id,intents.mode,intents.id)),
 case when intents.kind<>'payment' and intents.state='approval_pending' then cufs.approvals_of(intents.tenant_id,'request',intents.id) end,
 array[intents.mandate_id::text,(select v.mandate_id::text from cufs.approvals v where (v.tenant_id,v.mode,v.intent_id)=(intents.tenant_id,intents.mode,intents.id))]`

func scan(row pgx.Row) (financial.Intent, error) {
	var i financial.Intent
	var at, changed time.Time
	var recipient string
	var payee, hold, batch, closing, lent []*string
	e := row.Scan(&i.ID, &i.Kind, &i.AmountMinor, &i.Currency, &i.Reference, &i.State, &i.CreatedBy, &at, &i.Mode, &i.PaymentID, &changed, &i.PaymentAmountMinor,
		&i.ApplicationID, &i.Application, &i.CustomerID, &i.Customer, &i.Channel, &i.Reason, &i.DecisionReason, &i.RefundedMinor, &i.RefundPendingMinor, &i.FailureReason, &i.FeeMinor, &i.Tariff, &i.Settlement,
		&i.DisputeID, &i.DisputeState, &i.DisputedMinor, &recipient, &payee, &i.CardID, &i.CustomerEmail, &i.FromShares, &i.SharedMinor, &hold, &batch, &closing, &i.Approvals, &lent)
	i.CreatedAt, i.UpdatedAt = at.UTC().Format(time.RFC3339Nano), changed.UTC().Format(time.RFC3339Nano)
	if errors.Is(e, pgx.ErrNoRows) {
		return i, ErrNotFound
	}
	if e == nil && recipient != "" && len(payee) == 6 {
		p := financial.Payee{ID: recipient, Reference: payee[0]}
		for to, v := range []*string{&p.BankCode, &p.Bank, &p.Holder, &p.Last4, &p.State} {
			if payee[to+1] != nil {
				*v = *payee[to+1]
			}
		}
		i.Recipient = &p
	}
	// A case that was just stopped still counts as looked at, until the worker acts on it.
	if e == nil && len(hold) == 2 {
		if i.Hold = "in_review"; hold[1] != nil {
			i.Hold, i.HoldUntil = "waiting", *hold[1]
		}
	}
	for to, v := range closing {
		if v != nil {
			*[]*string{&i.ExpiresAt, &i.Replaces, &i.Closed, &i.ClosedReason, &i.ReplacedBy}[to] = *v
		}
	}
	for to, v := range lent {
		if v != nil {
			*[]*string{&i.MandateID, &i.DecisionMandateID}[to] = *v
		}
	}
	if e == nil && len(batch) == 2 {
		if i.BatchID = *batch[0]; batch[1] != nil {
			i.SendAt = *batch[1]
		}
	}
	if i.State == "sandbox_confirmed" { // its last change
		i.SettlesOn = AvailableOn(lagosDate(changed)).Format(time.DateOnly)
	}
	return i, e
}
func get(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (financial.Intent, error) {
	q := "select " + intentColumns + " from cufs.intents where tenant_id=$1 and mode='sandbox' and id=$2"
	if lock {
		q += " for update"
	}
	return scan(tx.QueryRow(ctx, q, tenant, id))
}

// activeRecipient checks that money may go to a recipient. No recipient: a transfer that is not a payout.
func activeRecipient(ctx context.Context, tx pgx.Tx, tenant, id string) error {
	if id == "" {
		return nil
	}
	var state string
	e := tx.QueryRow(ctx, "select state from cufs.recipients where tenant_id=$1 and mode='sandbox' and id=$2", tenant, id).Scan(&state)
	switch {
	case errors.Is(e, pgx.ErrNoRows):
		return ErrRecipientNotFound
	case e == nil && state != "active":
		return ErrRecipientDisabled
	}
	return e
}

// checkRefund requires a confirmed payment with enough left to refund, and a balance that can pay for it. Every refund
// that was not turned down counts, and so does a dispute. The first lock makes everything that takes money from the shop
// take turns, the second one the refunds of one payment. The sums must stay separate statements, so that they see what
// was committed while waiting.
func checkRefund(ctx context.Context, tx pgx.Tx, tenant string, in financial.CreateIntent) error {
	if e := payoutLock(ctx, tx, tenant); e != nil {
		return e
	}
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
	used, e := reserved(ctx, tx, tenant, in.PaymentID)
	if e == nil && in.AmountMinor > pay.AmountMinor-used {
		e = ErrRefundExceedsPayment
	}
	if e != nil {
		return e
	}
	return canRefund(ctx, tx, tenant, in.PaymentID, in.AmountMinor)
}

// canRefund checks that the shop's money covers a refund. Money that only becomes available on a later day counts too.
// The balance may go below zero by the fees of refunded payments and no further: the shop received a payment less its
// fee, so without this nobody could give back a whole payment. Once a payment is settled its fee was made up for,
// and a fee that was given back needs no making up.
func canRefund(ctx context.Context, tx pgx.Tx, tenant, payment string, amount int64) error {
	m, e := money(ctx, tx, tenant)
	if e != nil {
		return e
	}
	var fees int64
	if e = tx.QueryRow(ctx, `select coalesce(sum(p.fee_minor),0)::bigint from cufs.intents p where p.tenant_id=$1 and p.mode='sandbox' and p.kind='payment' and (p.id=$2 or
   (exists(select 1 from cufs.intents r where r.tenant_id=p.tenant_id and r.mode=p.mode and r.payment_id=p.id and r.state in `+taken+`)
    and not exists(select 1 from cufs.settled_payments s where (s.tenant_id,s.mode,s.payment_id)=(p.tenant_id,p.mode,p.id))))
   and not exists(select 1 from cufs.journal j join cufs.postings v on (v.tenant_id,v.mode,v.reverses)=(j.tenant_id,j.mode,j.id) where (j.tenant_id,j.mode,j.intent_id)=(p.tenant_id,p.mode,p.id) and j.entry='fee')`, tenant, payment).Scan(&fees); e != nil {
		return e
	}
	if amount > m.total-m.held()+fees {
		return ErrNotEnoughFunds
	}
	return nil
}

// reserved is what refunds and a dispute already take of a payment.
func reserved(ctx context.Context, tx pgx.Tx, tenant, payment string) (n int64, e error) {
	e = tx.QueryRow(ctx, `select ((select coalesce(sum(amount_minor),0) from cufs.intents where tenant_id=$1 and mode='sandbox' and payment_id=$2 and state in `+taken+`)
   +(select coalesce(sum(amount_minor),0) from cufs.disputes where tenant_id=$1 and mode='sandbox' and payment_id=$2 and state not in ('won','withdrawn')))::bigint`, tenant, payment).Scan(&n)
	return
}
func (f Financial) event(ctx context.Context, tx pgx.Tx, p identity.Principal, typ, id string) error {
	if _, e := tx.Exec(ctx, `insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) values($1,'sandbox',$2,$3,$4)`, p.TenantID, Actor(p), typ, id); e != nil {
		return e
	}
	return f.Publisher.Publish(ctx, tx, events.Event{TenantID: p.TenantID, Mode: "sandbox", Type: typ, AggregateID: id, Version: 1})
}
func (f Financial) Create(ctx context.Context, p identity.Principal, in financial.CreateIntent, key string) (out financial.Intent, replay bool, e error) {
	if !p.Allows("create") && (in.MandateID == "" || !p.Allows("borrow")) || (in.MandateID != "" && !p.Allows("borrow")) {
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
		if e = f.expiry(&in); e != nil {
			return e
		}
		if _, e = f.request(ctx, tx, p.TenantID, Actor(p), p.Role, id, in, nil); e != nil {
			return e
		}
		if out, e = get(ctx, tx, p.TenantID, id, false); e != nil { // how many must approve is known once it is there
			return e
		}
		return f.event(ctx, tx, p, "intent.created", id)
	})
	return
}

// purse remembers what can still be paid out, so that many transfers in one transaction read the books once. The caller holds
// the payoutLock, so nobody else takes from it. The key is the recipient whose shares are paid out, or empty for the shop's
// own money. Nil remembers nothing.
type purse map[string]int64

func purseKey(in financial.CreateIntent) string {
	if in.FromShares {
		return in.RecipientID
	}
	return ""
}
func (l purse) of(ctx context.Context, tx pgx.Tx, tenant string, in financial.CreateIntent, at time.Time) (available int64, e error) {
	if known, ok := l[purseKey(in)]; ok {
		return known, nil
	}
	if in.FromShares {
		var a Aside
		a, e = receiverHas(ctx, tx, tenant, in.RecipientID, at)
		available = a.available()
	} else {
		_, available, e = balance(ctx, tx, tenant, at)
	}
	if l != nil && e == nil {
		l[purseKey(in)] = available
	}
	return
}
func (l purse) take(in financial.CreateIntent) {
	if l != nil {
		l[purseKey(in)] -= in.AmountMinor
	}
}

// request writes down what actor asks for, after checking that there is money for it.
func (f Financial) request(ctx context.Context, tx pgx.Tx, tenant, actor, role, id string, in financial.CreateIntent, left purse) (out financial.Intent, e error) {
	if in.Kind == "refund" {
		if e = checkRefund(ctx, tx, tenant, in); e != nil {
			return out, e
		}
	}
	if in.Kind == "transfer" {
		if e = payoutLock(ctx, tx, tenant); e != nil {
			return out, e
		}
		if e = activeRecipient(ctx, tx, tenant, in.RecipientID); e != nil {
			return out, e
		}
		available, e := left.of(ctx, tx, tenant, in, f.now())
		if e != nil {
			return out, e
		}
		if in.AmountMinor > available {
			return out, ErrNotEnoughFunds
		}
		left.take(in)
	}
	if in.Kind == "payment" {
		if e = paymentAllowed(ctx, tx, tenant, in.AmountMinor); e != nil {
			return out, e
		}
	} else { // both kinds have the payoutLock by now
		if e = covered(ctx, tx, tenant, in.MandateID, actor, "ask", in.Kind, &in.AmountMinor, in.RecipientID, id); e != nil {
			return out, e
		}
		if e = withinLimits(ctx, tx, tenant, actor, role, in.Kind, in.AmountMinor); e != nil {
			return out, e
		}
	}
	// The stored hash keeps the empty reference, so a replay of the same request still matches.
	reference := in.Reference
	if reference == "" {
		reference = financial.SystemReference(in.Kind, id)
	}
	out, e = scan(tx.QueryRow(ctx, `insert into cufs.intents(tenant_id,mode,id,kind,amount_minor,currency,reference,state,created_by,payment_id,application_id,customer_id,channel,reason,recipient_id,from_shares,maker_role,expires_at,mandate_id)
    values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,nullif($9,'')::uuid,nullif($10,'')::uuid,nullif($11,'')::uuid,nullif($12,''),nullif($13,''),nullif($14,'')::uuid,$15,nullif($16,''),$17,nullif($18,'')::uuid) returning `+intentColumns,
		tenant, id, in.Kind, in.AmountMinor, in.Currency, reference, financial.InitialState(in.Kind), actor, in.PaymentID, in.ApplicationID, in.CustomerID, in.Channel, in.Reason, in.RecipientID, in.FromShares, role, in.ExpiresAt, in.MandateID))
	if isMissing(e) { // an application or customer that this merchant does not have
		return out, ErrNotFound
	}
	if isUnique(e) {
		return out, ErrConflict
	}
	return out, e
}
func (f Financial) Get(ctx context.Context, p identity.Principal, id string) (out financial.Intent, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { var x error; out, x = get(ctx, tx, p.TenantID, id, false); return x })
	return
}
func (f Financial) Decide(ctx context.Context, p identity.Principal, id, decision, reason string) (financial.Intent, error) {
	return f.DecideWith(ctx, p, id, decision, reason, "")
}

// DecideWith decides with a lent permission, or without one when mandate is empty. An owner needs none, so it is not used.
func (f Financial) DecideWith(ctx context.Context, p identity.Principal, id, decision, reason, mandate string) (out financial.Intent, e error) {
	if p.Role == "owner" {
		mandate = ""
	}
	if mandate == "" && !p.Allows("approve") || mandate != "" && !p.Allows("borrow") {
		return out, ErrForbidden
	}
	if decision != "approved" && decision != "rejected" {
		return out, ErrConflict
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// The rule on how many must approve does not change meanwhile.
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		i, e := get(ctx, tx, p.TenantID, id, true)
		if e != nil {
			return e
		}
		owner := p.Role == "owner"
		if i.CreatedBy == Actor(p) && !owner {
			return ErrForbidden
		}
		if i.State == decision {
			var checker, oldReason string
			if e = tx.QueryRow(ctx, `select checker,reason from cufs.approvals where tenant_id=$1 and mode='sandbox' and intent_id=$2`, p.TenantID, id).Scan(&checker, &oldReason); e != nil {
				if errors.Is(e, pgx.ErrNoRows) { // it was closed, nobody rejected it
					return ErrConflict
				}
				return e
			}
			if checker != Actor(p) || oldReason != reason || i.DecisionMandateID != mandate {
				return ErrConflict
			}
			out = i
			return nil
		}
		// Refunds requested before payments were linked cannot be checked, only rejected.
		if decision == "approved" && i.Kind == "refund" && i.PaymentID == "" {
			return ErrPaymentNotRefundable
		}
		if !financial.CanDecide(i.State, i.CreatedBy, Actor(p), owner) {
			return ErrConflict
		}
		if decision == "approved" && f.over(i) {
			return ErrExpired
		}
		// A payout to a recipient that was disabled while it waited can only be rejected.
		if decision == "approved" && i.Recipient != nil {
			if e = activeRecipient(ctx, tx, p.TenantID, i.Recipient.ID); e != nil {
				return e
			}
		}
		if decision == "approved" {
			if e = stillWithinLimits(ctx, tx, p.TenantID, id); e != nil {
				return e
			}
		}
		recipient, amount := "", (*int64)(nil) // no amount counts for a rejection
		if i.Recipient != nil {
			recipient = i.Recipient.ID
		}
		if decision == "approved" {
			amount = &i.AmountMinor
			// What was asked for with a lent permission must still be covered.
			if e = covered(ctx, tx, p.TenantID, i.MandateID, i.CreatedBy, "ask", i.Kind, amount, recipient, id); e != nil {
				return e
			}
		}
		if e = covered(ctx, tx, p.TenantID, mandate, Actor(p), "approve", i.Kind, amount, recipient, id); e != nil {
			return e
		}
		needed := 1
		if decision == "approved" {
			if mandate != "" && i.Approvals != nil && i.Approvals.Needed > 1 {
				return ErrMandateNeedMore
			}
			var last bool
			if last, needed, e = f.approves(ctx, tx, p, "request", id, reason); e != nil {
				return e
			}
			if !last {
				out, e = get(ctx, tx, p.TenantID, id, false)
				return e
			}
		}
		_, e = tx.Exec(ctx, `insert into cufs.approvals(tenant_id,mode,intent_id,maker,checker,decision,reason,by_owner,approvers,mandate_id) values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,nullif($9,'')::uuid)`, p.TenantID, id, i.CreatedBy, Actor(p), decision, reason, owner, needed, mandate)
		if e != nil {
			return e
		}
		out, e = scan(tx.QueryRow(ctx, "update cufs.intents set state=$3,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 returning "+intentColumns, p.TenantID, id, decision))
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
		// A checkout's payment is confirmed only by the customer paying it.
		if mine, e := isCheckoutPayment(ctx, tx, p.TenantID, id); e != nil || mine {
			return cmp.Or(e, ErrConflict)
		}
		out, e = f.confirm(ctx, tx, p, id, "")
		return e
	})
	return
}

// confirm books a created payment in the sandbox ledger with its fee. A checkout gives the channel the customer chose.
func (f Financial) confirm(ctx context.Context, tx pgx.Tx, p identity.Principal, id, channel string) (out financial.Intent, e error) {
	i, e := get(ctx, tx, p.TenantID, id, true)
	if e != nil {
		return out, e
	}
	if i.Kind != "payment" || i.State != "created" {
		return out, ErrConflict
	}
	if channel == "" {
		channel = i.Channel
	}
	{
		_, e = tx.Exec(ctx, `insert into cufs.ledger_accounts(tenant_id,mode,code,currency,normal_side)
   values($1,'sandbox','SIM_CLEARING','NGN','debit'),($1,'sandbox','SIM_MERCHANT_PAYABLE','NGN','credit'),($1,'sandbox','SIM_FEE_INCOME','NGN','credit') on conflict do nothing`, p.TenantID)
		if e != nil {
			return out, e
		}
		prices, e := pricing(ctx, tx)
		if e != nil {
			return out, e
		}
		fee := financial.Fee(i.AmountMinor, prices.rate(channel))
		for _, x := range []struct {
			entry, debit, credit string
			amount               int64
		}{{"payment", "SIM_CLEARING", "SIM_MERCHANT_PAYABLE", i.AmountMinor}, {"fee", "SIM_MERCHANT_PAYABLE", "SIM_FEE_INCOME", fee}} {
			if x.amount == 0 {
				continue
			}
			_, e = tx.Exec(ctx, `insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,entry)
   select $1,'sandbox',$2,d.id,c.id,$3,'NGN','sandbox_simulation',$4 from cufs.ledger_accounts d cross join cufs.ledger_accounts c
   where d.tenant_id=$1 and d.mode='sandbox' and d.code=$5 and c.tenant_id=$1 and c.mode='sandbox' and c.code=$6`, p.TenantID, id, x.amount, x.entry, x.debit, x.credit)
			if e != nil {
				return out, e
			}
		}
		out, e = scan(tx.QueryRow(ctx, "update cufs.intents set state='sandbox_confirmed',updated_at=now(),fee_minor=$3,tariff=$4,channel=nullif($5,'') where tenant_id=$1 and mode='sandbox' and id=$2 returning "+intentColumns, p.TenantID, id, fee, prices.Version, channel))
		if e != nil {
			return out, e
		}
	}
	return out, f.event(ctx, tx, p, "intent.sandbox_confirmed", id)
}

// FailSandbox pretends that the customer's payment did not go through. No money was or will be recorded.
func (f Financial) FailSandbox(ctx context.Context, p identity.Principal, id string) (out financial.Intent, e error) {
	if !p.Allows("simulate") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		i, e := get(ctx, tx, p.TenantID, id, true)
		if e != nil {
			return e
		}
		if i.State == "sandbox_failed" {
			out = i
			return nil
		}
		if i.Kind != "payment" || i.State != "created" {
			return ErrConflict
		}
		if mine, e := isCheckoutPayment(ctx, tx, p.TenantID, id); e != nil || mine {
			return cmp.Or(e, ErrConflict)
		}
		out, e = scan(tx.QueryRow(ctx, "update cufs.intents set state='sandbox_failed',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 returning "+intentColumns, p.TenantID, id))
		if e != nil {
			return e
		}
		return f.event(ctx, tx, p, "intent.sandbox_failed", id)
	})
	return
}
