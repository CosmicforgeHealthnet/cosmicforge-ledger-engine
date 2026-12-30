package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/jackc/pgx/v5"
)

var (
	ErrCardRemoved = errors.New("saved card removed")
	ErrCardExpired = errors.New("saved card expired")
)

// SavedCard is a card a customer chose to keep at checkout. Its number was never stored.
type SavedCard struct {
	ID         string     `json:"id"`
	CustomerID string     `json:"customer_id"`
	Customer   string     `json:"customer"`
	Brand      string     `json:"brand"`
	Last4      string     `json:"last4"`
	ExpMonth   int        `json:"exp_month"`
	ExpYear    int        `json:"exp_year"`
	State      string     `json:"state"` // active or removed
	SessionID  string     `json:"checkout_session_id"`
	CreatedAt  time.Time  `json:"created_at"`
	RemovedAt  *time.Time `json:"removed_at"`
}

const cardColumns = `select c.id::text,c.customer_id::text,coalesce(cu.reference,''),c.brand,c.last4,c.exp_month,c.exp_year,c.state,c.session_id::text,c.created_at,c.removed_at
 from cufs.saved_cards c left join cufs.customers cu on (cu.tenant_id,cu.mode,cu.id)=(c.tenant_id,c.mode,c.customer_id) where c.tenant_id=$1 and c.mode='sandbox'`

func oneCard(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (SavedCard, error) {
	q := cardColumns + " and c.id=$2"
	if lock {
		q += " for update of c"
	}
	rows, e := tx.Query(ctx, q, tenant, id)
	if e != nil {
		return SavedCard{}, e
	}
	out, e := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[SavedCard])
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return out, e
}

// saveCard keeps the card that just paid a session, when the customer chose to.
func (f Financial) saveCard(ctx context.Context, tx pgx.Tx, p identity.Principal, s *Session, code, later, brand, last4 string) error {
	if !s.SaveCard || !s.SaveRequested || s.CustomerID == "" {
		return nil
	}
	var id string
	if e := tx.QueryRow(ctx, `insert into cufs.saved_cards(tenant_id,mode,customer_id,session_id,brand,last4,exp_month,exp_year,later,provider)
  values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,$9) returning id::text`, p.TenantID, s.CustomerID, s.ID, brand, last4, s.ExpMonth, s.ExpYear, later, code).Scan(&id); e != nil {
		return e
	}
	if _, e := tx.Exec(ctx, "update cufs.checkout_sessions set saved_card_id=$3 where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, s.ID, id); e != nil {
		return e
	}
	s.SavedCardID = id
	return f.event(ctx, tx, p, "card.saved", id)
}

// CardFilter narrows the list. Empty values match everything.
type CardFilter struct {
	Customer, State string
	Limit, Offset   int
}

// SavedCards lists a shop's saved cards, the newest first.
func (f Financial) SavedCards(ctx context.Context, p identity.Principal, in CardFilter) (out []SavedCard, total int, e error) {
	out = []SavedCard{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	const where = " and ($2='' or c.customer_id::text=$2) and ($3='' or c.state=$3)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.saved_cards c where c.tenant_id=$1 and c.mode='sandbox'"+where, p.TenantID, in.Customer, in.State).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, cardColumns+where+" order by c.created_at desc,c.id desc limit $4 offset $5", p.TenantID, in.Customer, in.State, in.Limit, in.Offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows(out, rows, pgx.RowToStructByPos[SavedCard])
		return e
	})
	return
}

// GetSavedCard gives one saved card of the shop.
func (f Financial) GetSavedCard(ctx context.Context, p identity.Principal, id string) (out SavedCard, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { var x error; out, x = oneCard(ctx, tx, p.TenantID, id, false); return x })
	return
}

// RemoveSavedCard stops all later charges of a card. Removing a removed card changes nothing.
func (f Financial) RemoveSavedCard(ctx context.Context, p identity.Principal, id string) (out SavedCard, e error) {
	if !p.Allows("create") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		tag, e := tx.Exec(ctx, "update cufs.saved_cards set state='removed',removed_by=$3,removed_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 and state='active'", p.TenantID, id, Actor(p))
		if e != nil {
			return e
		}
		if out, e = oneCard(ctx, tx, p.TenantID, id, false); e != nil || tag.RowsAffected() == 0 {
			return e
		}
		return f.event(ctx, tx, p, "card.removed", id)
	})
	return
}

// Charge is what a shop asks of a saved card.
type Charge struct {
	AmountMinor   int64  `json:"amount_minor"`
	Currency      string `json:"currency"`
	Reference     string `json:"reference,omitempty"`
	ApplicationID string `json:"application_id,omitempty"`
}

// ChargeSavedCard takes a payment from a saved card at once, with no customer there. In the sandbox the test
// card decides: most are approved, one is declined, as a card that ran out of money. Both are final, and both
// are sent as webhooks. When the provider does not answer the payment stays created, and the answer comes as a webhook. The same key and request give the same payment again.
func (f Financial) ChargeSavedCard(ctx context.Context, p identity.Principal, card string, in Charge, key string) (out financial.Intent, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	data, _ := json.Marshal(struct {
		Card string `json:"card"`
		Charge
	}{card, in})
	h := sha256.Sum256(data)
	hash := hex.EncodeToString(h[:])
	var ask provider.Charge
	var code string
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, `insert into cufs.idempotency(tenant_id,mode,actor,operation,key,request_hash,resource_id)
    values($1,'sandbox',$2,'charge_card',$3,$4,gen_random_uuid()) on conflict do nothing returning resource_id::text`, p.TenantID, Actor(p), key, hash).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			var old string
			if e = tx.QueryRow(ctx, `select request_hash,resource_id::text from cufs.idempotency where tenant_id=$1 and mode='sandbox' and actor=$2 and operation='charge_card' and key=$3`, p.TenantID, Actor(p), key).Scan(&old, &id); e != nil {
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
		c, e := oneCard(ctx, tx, p.TenantID, card, true)
		if e != nil {
			return e
		}
		if c.State != "active" {
			return ErrCardRemoved
		}
		lagos := f.now().In(time.FixedZone("WAT", 3600))
		if c.ExpYear < lagos.Year() || (c.ExpYear == lagos.Year() && c.ExpMonth < int(lagos.Month())) {
			return ErrCardExpired
		}
		var later, holder string
		if e = tx.QueryRow(ctx, "select later,provider from cufs.saved_cards where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, card).Scan(&later, &holder); e != nil {
			return e
		}
		reference := in.Reference
		if reference == "" {
			reference = financial.SystemReference("payment", id)
		}
		if e = paymentAllowed(ctx, tx, p.TenantID, in.AmountMinor); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `insert into cufs.intents(tenant_id,mode,id,kind,amount_minor,currency,reference,state,created_by,application_id,customer_id,channel,card_id)
    values($1,'sandbox',$2,'payment',$3,$4,$5,'created',$6,nullif($7,'')::uuid,$8::uuid,'card',$9::uuid)`,
			p.TenantID, id, in.AmountMinor, in.Currency, reference, Actor(p), in.ApplicationID, c.CustomerID, card)
		if isMissing(e) {
			return ErrNotFound
		}
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if e = f.event(ctx, tx, p, "intent.created", id); e != nil {
			return e
		}
		// Written down before anything is sent. The question itself comes after this transaction, because a provider may be slow.
		ask = provider.Charge{ShopID: p.TenantID, PaymentID: id, Key: id, Currency: in.Currency, AmountMinor: in.AmountMinor, Card: later, Saved: true}
		code, e = f.takeCharge(ctx, tx, ask, holder, cardTry{Card: later, Saved: true})
		return e
	})
	if e != nil || replay {
		return
	}
	answer, problem := f.asks(ctx, code, func(ctx context.Context, t provider.CardTaker) (provider.Collected, error) { return t.Charge(ctx, ask) })
	return f.settleSaved(ctx, p, ask, code, true, problem, answer)
}
