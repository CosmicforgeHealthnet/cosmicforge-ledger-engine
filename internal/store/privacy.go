package store

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	ErrStillInUse = errors.New("something still needs these details")
	ErrMustBeKept = errors.New("CosmicForge must keep these details for now")
)

// Purpose is something a customer can agree to.
type Purpose struct {
	Code  string `json:"code"`
	About string `json:"about"`
}

// Consent is what a customer agreed to, for how long, and whether it still holds.
type Consent struct {
	ID          string     `json:"id"`
	CustomerID  string     `json:"customer_id"`
	Purpose     string     `json:"purpose"`
	Notice      string     `json:"notice"`
	Source      string     `json:"source"` // checkout or shop
	State       string     `json:"state"`  // active, ended or withdrawn
	CardID      *string    `json:"card_id"`
	RecordedBy  string     `json:"recorded_by"`
	GivenAt     time.Time  `json:"given_at"`
	EndsAt      time.Time  `json:"ends_at"`
	WithdrawnAt *time.Time `json:"withdrawn_at"`
}

const consentColumns = `select c.id::text,c.customer_id::text,c.purpose,c.notice,c.source,case when c.withdrawn_at is not null then 'withdrawn' when c.ends_at<=now() then 'ended' else 'active' end,
 c.card_id::text,c.recorded_by,c.given_at,c.ends_at,c.withdrawn_at from cufs.consents c where c.tenant_id=$1 and c.mode='sandbox'`

// Purposes lists what a customer can agree to.
func (f Financial) Purposes(ctx context.Context, p identity.Principal) (out []Purpose, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	rows, e := f.Pool.Query(ctx, "select code,about from cufs.consent_purposes order by code")
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Purpose])
}

// customerThere says whether the shop has the customer. An erased one still has a history.
func customerThere(ctx context.Context, tx pgx.Tx, tenant, id string) (erased bool, e error) {
	e = tx.QueryRow(ctx, "select erased_at is not null from cufs.customers where tenant_id=$1 and mode='sandbox' and id=$2", tenant, id).Scan(&erased)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return
}

// Consents lists what a customer agreed to, the newest first.
func (f Financial) Consents(ctx context.Context, p identity.Principal, customer string) (out []Consent, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, e := customerThere(ctx, tx, p.TenantID, customer); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, consentColumns+" and c.customer_id=$2 order by c.given_at desc,c.id desc limit 500", p.TenantID, customer)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]Consent{}, rows, pgx.RowToStructByPos[Consent])
		return e
	})
	return
}

// NewConsent is what a shop writes down when a customer agreed to something with it.
type NewConsent struct {
	Purpose string    `json:"purpose"`
	Notice  string    `json:"notice"`
	EndsAt  time.Time `json:"ends_at"`
}

var notice = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

// GiveConsent records what a customer agreed to. A card's consent is only ever given by the customer, on the checkout page.
func (f Financial) GiveConsent(ctx context.Context, p identity.Principal, customer string, in NewConsent) (out Consent, e error) {
	if !p.Allows("consent") {
		return out, ErrForbidden
	}
	now := time.Now()
	if in.Purpose == "" || in.Purpose == "saved_card" || !notice.MatchString(in.Notice) || !in.EndsAt.After(now) || in.EndsAt.After(now.AddDate(5, 0, -1)) {
		return out, ErrInvalid
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var known bool
		if e := tx.QueryRow(ctx, "select exists(select 1 from cufs.consent_purposes where code=$1)", in.Purpose).Scan(&known); e != nil {
			return e
		}
		if !known {
			return ErrInvalid
		}
		var id string
		if e := tx.QueryRow(ctx, `insert into cufs.consents(tenant_id,mode,customer_id,purpose,notice,source,recorded_by,ends_at) values($1,'sandbox',$2,$3,$4,'shop',$5,$6) returning id::text`,
			p.TenantID, customer, in.Purpose, in.Notice, Actor(p), in.EndsAt).Scan(&id); isMissing(e) {
			return ErrNotFound
		} else if e != nil {
			return e
		}
		if e := one(&out)(consentRow(ctx, tx, p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "consent.given", id)
	})
	return
}
func consentRow(ctx context.Context, tx pgx.Tx, tenant, id string) ([]Consent, error) {
	rows, e := tx.Query(ctx, consentColumns+" and c.id=$2", tenant, id)
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Consent])
}

// WithdrawConsent ends a consent now, with every other one of the customer for the same purpose. A card is removed with its consent.
func (f Financial) WithdrawConsent(ctx context.Context, p identity.Principal, id string) (out Consent, e error) {
	if !p.Allows("consent") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := one(&out)(consentRow(ctx, tx, p.TenantID, id)); e != nil {
			return e
		}
		if out.CardID != nil && !p.Allows("create") { // as with removing the card itself
			return ErrForbidden
		}
		if out.CardID != nil { // whoever charges or removes a card locks the card first
			if _, e := tx.Exec(ctx, "select 1 from cufs.saved_cards where tenant_id=$1 and mode='sandbox' and id=$2 for update", p.TenantID, *out.CardID); e != nil {
				return e
			}
		}
		rows, e := tx.Query(ctx, `update cufs.consents c set withdrawn_at=now(),withdrawn_by=$3 where c.tenant_id=$1 and c.mode='sandbox' and c.withdrawn_at is null
   and (c.id=$2 or ($4::text is null and c.card_id is null and c.customer_id=$5 and c.purpose=$6)) returning c.id::text`, p.TenantID, id, Actor(p), out.CardID, out.CustomerID, out.Purpose)
		if e != nil {
			return e
		}
		ended, e := pgx.CollectRows(rows, pgx.RowTo[string])
		if e != nil {
			return e
		}
		for _, x := range ended {
			if e = f.event(ctx, tx, p, "consent.withdrawn", x); e != nil {
				return e
			}
		}
		if len(ended) > 0 && out.CardID != nil {
			if e = f.event(ctx, tx, p, "card.removed", *out.CardID); e != nil {
				return e
			}
		}
		return one(&out)(consentRow(ctx, tx, p.TenantID, id))
	})
	return
}

// PrivacyRequest says what was asked about somebody's details and what came of it. It never repeats the details.
type PrivacyRequest struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`    // export, correction, erasure or retention
	Outcome    string          `json:"outcome"` // done, still_in_use or must_be_kept
	CustomerID *string         `json:"customer_id"`
	SessionID  *string         `json:"checkout_session_id"`
	Actor      string          `json:"actor"`
	Reason     string          `json:"reason"`
	Details    json.RawMessage `json:"details"`
	CreatedAt  time.Time       `json:"created_at"`
}

const privacyColumns = "select id::text,kind,outcome,customer_id::text,session_id::text,actor,reason,details,created_at from cufs.privacy_requests where tenant_id=$1 and mode='sandbox'"

// PrivacyRequests lists them, the newest first.
func (f Financial) PrivacyRequests(ctx context.Context, p identity.Principal, customer string, limit, offset int) (out []PrivacyRequest, total int, e error) {
	if !p.Allows("see_privacy") {
		return nil, 0, ErrForbidden
	}
	const where = " and ($2='' or customer_id::text=$2)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.privacy_requests where tenant_id=$1 and mode='sandbox'"+where, p.TenantID, customer).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, privacyColumns+where+" order by created_at desc,id desc limit $3 offset $4", p.TenantID, customer, limit, offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]PrivacyRequest{}, rows, pgx.RowToStructByPos[PrivacyRequest])
		return e
	})
	return
}

// customerData is everything a shop has here about one customer, in the order they would ask for it. $1 is the shop and $2 the customer.
const customerData = `with pay as (select * from cufs.intents where tenant_id=$1 and mode='sandbox' and customer_id=$2 and kind='payment')
select jsonb_build_object('customer',(select jsonb_build_object('id',c.id,'reference',c.reference,'email',c.email,'created_at',c.created_at,'erased_at',c.erased_at) from cufs.customers c where c.tenant_id=$1 and c.mode='sandbox' and c.id=$2),
 'checkouts',(select coalesce(jsonb_agg(jsonb_build_object('id',s.id,'payment_id',s.payment_id,'state',s.state,'description',s.description,'items',s.items,'email',s.customer_email,'phone',s.customer_phone,'metadata',s.metadata,'return_url',s.return_url,
   'paid_with',s.method,'card_brand',s.card_brand,'card_last4',s.card_last4,'created_at',s.created_at,'paid_at',s.paid_at,'erased_at',s.erased_at) order by s.created_at,s.id),'[]') from cufs.checkout_sessions s where s.tenant_id=$1 and s.mode='sandbox' and s.payment_id in (select id from pay)),
 'payments',(select coalesce(jsonb_agg(jsonb_build_object('id',i.id,'reference',i.reference,'amount_minor',i.amount_minor::text,'currency',i.currency,'state',i.state,'channel',i.channel,'reason',i.reason,'card_id',i.card_id,'created_at',i.created_at) order by i.created_at,i.id),'[]') from pay i),
 'refunds',(select coalesce(jsonb_agg(jsonb_build_object('id',i.id,'payment_id',i.payment_id,'reference',i.reference,'amount_minor',i.amount_minor::text,'currency',i.currency,'state',i.state,'reason',i.reason,'created_at',i.created_at) order by i.created_at,i.id),'[]')
   from cufs.intents i where i.tenant_id=$1 and i.mode='sandbox' and i.payment_id in (select id from pay)),
 'disputes',(select coalesce(jsonb_agg(jsonb_build_object('id',d.id,'payment_id',d.payment_id,'reason',d.reason,'state',d.state,'amount_minor',d.amount_minor::text,'currency',d.currency,'statement',d.statement,'opened_at',d.opened_at,'closed_at',d.closed_at,
   'files',(select coalesce(jsonb_agg(jsonb_build_object('kind',x.kind,'name',x.name,'uploaded_at',x.uploaded_at) order by x.kind),'[]') from cufs.dispute_files x where x.tenant_id=$1 and x.mode='sandbox' and x.dispute_id=d.id)) order by d.opened_at,d.id),'[]')
   from cufs.disputes d where d.tenant_id=$1 and d.mode='sandbox' and d.payment_id in (select id from pay)),
 'cards',(select coalesce(jsonb_agg(jsonb_build_object('id',c.id,'brand',c.brand,'last4',c.last4,'exp_month',c.exp_month,'exp_year',c.exp_year,'state',c.state,'created_at',c.created_at,'removed_at',c.removed_at) order by c.created_at,c.id),'[]') from cufs.saved_cards c where c.tenant_id=$1 and c.mode='sandbox' and c.customer_id=$2),
 'consents',(select coalesce(jsonb_agg(jsonb_build_object('id',c.id,'purpose',c.purpose,'notice',c.notice,'source',c.source,'card_id',c.card_id,'given_at',c.given_at,'ends_at',c.ends_at,'withdrawn_at',c.withdrawn_at) order by c.given_at,c.id),'[]') from cufs.consents c where c.tenant_id=$1 and c.mode='sandbox' and c.customer_id=$2),
 'requests',(select coalesce(jsonb_agg(jsonb_build_object('id',q.id,'kind',q.kind,'outcome',q.outcome,'created_at',q.created_at) order by q.created_at,q.id),'[]') from cufs.privacy_requests q where q.tenant_id=$1 and q.mode='sandbox' and q.customer_id=$2))`

// ExportCustomer gives everything about one customer, for the shop to hand to them. That it was asked for is written down.
func (f Financial) ExportCustomer(ctx context.Context, p identity.Principal, customer, reason string) (out json.RawMessage, e error) {
	if !p.Allows("privacy") {
		return nil, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, e := customerThere(ctx, tx, p.TenantID, customer); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, "insert into cufs.privacy_requests(tenant_id,mode,kind,customer_id,outcome,actor,reason) values($1,'sandbox','export',$2,'done',$3,$4)", p.TenantID, customer, Actor(p), reason); e != nil {
			return e
		}
		if e := tx.QueryRow(ctx, customerData, p.TenantID, customer).Scan(&out); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "customer.exported", customer)
	})
	return
}

// asked runs one of the database's privacy functions. A refusal is saved with its reason before it is answered.
func (f Financial) asked(ctx context.Context, p identity.Principal, event, about, sql string, args ...any) (out PrivacyRequest, e error) {
	if !p.Allows("privacy") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, "select id::text from "+sql, append([]any{p.TenantID, about}, args...)...).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		rows, e := tx.Query(ctx, privacyColumns+" and id=$2", p.TenantID, id)
		if e != nil {
			return e
		}
		if out, e = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[PrivacyRequest]); e != nil || out.Outcome != "done" {
			return e
		}
		return f.event(ctx, tx, p, event, about)
	})
	if e == nil {
		e = map[string]error{"still_in_use": ErrStillInUse, "must_be_kept": ErrMustBeKept}[out.Outcome]
	}
	return
}

// EraseCustomer removes who a customer is and everything they typed, and keeps the money records.
func (f Financial) EraseCustomer(ctx context.Context, p identity.Principal, customer, reason string) (PrivacyRequest, error) {
	return f.asked(ctx, p, "customer.erased", customer, "cufs.erase_customer($1,$2,$3,$4)", Actor(p), reason)
}

// EraseCheckout does the same for one closed checkout, for somebody who paid without a customer record.
func (f Financial) EraseCheckout(ctx context.Context, p identity.Principal, session, reason string) (PrivacyRequest, error) {
	return f.asked(ctx, p, "checkout.erased", session, "cufs.erase_checkout($1,$2,$3,$4)", Actor(p), reason)
}

// Correction changes what is wrong about a customer. What is null stays.
type Correction struct {
	Reference *string `json:"reference"`
	Email     *string `json:"email"`
	Reason    string  `json:"reason"`
}

func (f Financial) CorrectCustomer(ctx context.Context, p identity.Principal, customer string, in Correction) (PrivacyRequest, error) {
	if (in.Reference == nil && in.Email == nil) || !shortText(in.Reason, 500) || (in.Reference != nil && (!shortText(*in.Reference, 100) || len(*in.Reference) > 100)) || (in.Email != nil && !checkout.ValidEmail(*in.Email)) {
		return PrivacyRequest{}, ErrInvalid
	}
	return f.asked(ctx, p, "customer.corrected", customer, "cufs.correct_customer($1,$2,$3,$4,$5,$6)", in.Reference, in.Email, Actor(p), in.Reason)
}

// Hold keeps details that must not be erased: of a whole shop, one customer or one payment.
type Hold struct {
	ID         string     `json:"id"`
	ShopID     string     `json:"merchant_id"`
	Shop       string     `json:"shop"`
	CustomerID *string    `json:"customer_id"`
	PaymentID  *string    `json:"payment_id"`
	Reason     string     `json:"reason"`
	SetBy      string     `json:"set_by"`
	SetAt      time.Time  `json:"set_at"`
	EndedBy    *string    `json:"ended_by"`
	EndReason  *string    `json:"end_reason"`
	EndedAt    *time.Time `json:"ended_at"`
}

// Holds lists the newest 500 that are open, or also those that ended.
func (a Accounts) Holds(ctx context.Context, session string, all bool) ([]Hold, error) {
	return staffRows[Hold](ctx, a, "select id::text,shop_id::text,shop,customer_id::text,payment_id::text,reason,set_by,set_at,ended_by,end_reason,ended_at from cufs.staff_holds($1,$2)", Digest(session), all)
}

type NewHold struct {
	ShopID     string `json:"merchant_id"`
	CustomerID string `json:"customer_id"`
	PaymentID  string `json:"payment_id"`
	Reason     string `json:"reason"`
}

func (a Accounts) SetHold(ctx context.Context, session string, in NewHold) (id string, e error) {
	valid := func(v string) bool { return v == "" || financial.ValidID(v) }
	if in.ShopID == "" || !valid(in.ShopID) || !valid(in.CustomerID) || !valid(in.PaymentID) || (in.CustomerID != "" && in.PaymentID != "") || !shortText(in.Reason, 500) {
		return "", ErrInvalid
	}
	e = staffError(a.Pool.QueryRow(ctx, "select cufs.staff_hold($1,$2,nullif($3,'')::uuid,nullif($4,'')::uuid,$5)::text", Digest(session), in.ShopID, in.CustomerID, in.PaymentID, in.Reason).Scan(&id))
	return
}
func (a Accounts) EndHold(ctx context.Context, session, id, reason string) error {
	if !shortText(reason, 500) {
		return ErrInvalid
	}
	return a.staffDo(ctx, "select cufs.staff_hold_end($1,$2,$3)", Digest(session), id, reason)
}

// RetentionRule says how many days something is kept without anybody asking. Null means until somebody asks.
type RetentionRule struct {
	What   string    `json:"what"`
	Days   *int      `json:"days"`
	Reason string    `json:"reason"`
	SetAt  time.Time `json:"set_at"`
}

func (m Merchants) Retention(ctx context.Context) ([]RetentionRule, error) {
	rows, e := m.Pool.Query(ctx, "select what,days,reason,set_at from cufs.retention_rules order by what")
	if e != nil {
		return nil, failed("list the retention rules", e)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[RetentionRule])
}

// SetRetention is for the operator command. The daily clean-up erases what is older, and cannot bring it back.
func (m Merchants) SetRetention(ctx context.Context, what string, days *int, reason string) error {
	if (what != "checkout_details" && what != "closed_accounts") || (days != nil && (*days < 30 || *days > 3650)) || !shortText(reason, 450) {
		return errors.New("the rules are checkout_details and closed_accounts; give 30 to 3650 days or none, and a reason")
	}
	e := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "update cufs.retention_rules set days=$2,reason=$3,set_at=now() where what=$1", what, days, reason); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, "insert into cufs.staff_events(action,note) values('retention.set',$1||', '||coalesce($2::integer||' days','no days')||': '||$3)", what, days, reason)
		return e
	})
	if e != nil {
		return failed("set the retention rule", e)
	}
	return nil
}
