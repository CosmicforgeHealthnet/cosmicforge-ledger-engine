package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// CheckoutPrefix starts every checkout link token.
const CheckoutPrefix = "cs_test_"

var (
	ErrAlreadyPaid   = errors.New("already paid")
	ErrClosed        = errors.New("checkout closed")
	ErrBlocked       = errors.New("temporarily blocked")
	ErrEmailRequired = errors.New("email required")
	ErrMethod        = errors.New("payment method not offered")
	ErrWrongStep     = errors.New("not at this step")
)

// Session is a checkout session as the shop sees it.
type Session struct {
	ID              string          `json:"id"`
	PaymentID       string          `json:"payment_id"`
	ApplicationID   string          `json:"application_id,omitempty"`
	State           string          `json:"state"`
	AmountMinor     int64           `json:"amount_minor"`
	Currency        string          `json:"currency"`
	Reference       string          `json:"reference"`
	Description     string          `json:"description,omitempty"`
	Items           []checkout.Item `json:"items"`
	CustomerEmail   string          `json:"customer_email,omitempty"`
	EmailLocked     bool            `json:"-"`
	CustomerPhone   string          `json:"customer_phone,omitempty"`
	Methods         []string        `json:"methods"`
	ReturnURL       string          `json:"return_url"`
	ExpiresAt       time.Time       `json:"expires_at"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	Method          string          `json:"method,omitempty"`
	CardBrand       string          `json:"card_brand,omitempty"`
	CardLast4       string          `json:"card_last4,omitempty"`
	Failures        int             `json:"failed_attempts"`
	BlockedUntil    *time.Time      `json:"blocked_until"`
	TransferBank    string          `json:"-"`
	TransferAccount string          `json:"-"`
	ReceivedMinor   int64           `json:"received_minor"`
	ReturnedMinor   int64           `json:"returned_minor"`
	PaidAt          *time.Time      `json:"paid_at"`
	ClosedAt        *time.Time      `json:"closed_at"`
	ReceiptState    string          `json:"receipt_state"`
	CustomerID      string          `json:"customer_id,omitempty"`
	// SaveCard says that the customer is offered to keep the card; SavedCardID is the card they kept.
	SaveCard      bool   `json:"save_card"`
	SaveRequested bool   `json:"-"`
	ExpMonth      int    `json:"-"`
	ExpYear       int    `json:"-"`
	SavedCardID   string `json:"saved_card_id,omitempty"`
	// Metadata is the shop's own, as it gave it. Never shown on the checkout page.
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// Open says whether the customer can still pay.
func (s Session) Open() bool { return s.ClosedAt == nil }

// Blocked says whether too many failed attempts stop paying for now.
func (s Session) Blocked(now time.Time) bool {
	return s.BlockedUntil != nil && s.BlockedUntil.After(now)
}

const sessionColumns = `s.id::text,s.payment_id::text,coalesce(i.application_id::text,''),s.state,i.amount_minor,i.currency,i.reference,coalesce(s.description,''),s.items,
 coalesce(s.customer_email,''),s.email_locked,coalesce(s.customer_phone,''),s.methods,s.return_url,s.expires_at,s.created_at,s.updated_at,coalesce(s.method,''),
 coalesce(s.card_brand,''),coalesce(s.card_last4,''),s.failures,s.blocked_until,coalesce(s.transfer_bank,''),coalesce(s.transfer_account,''),
 s.received_minor,s.returned_minor,s.paid_at,s.closed_at,s.receipt_state,coalesce(i.customer_id::text,''),s.save_offered,s.save_requested,
 coalesce(s.card_exp_month,0),coalesce(s.card_exp_year,0),coalesce(s.saved_card_id::text,''),s.metadata
 from cufs.checkout_sessions s join cufs.intents i on (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.payment_id)`

func scanSession(row pgx.Row) (Session, error) {
	var s Session
	var items []byte
	e := row.Scan(&s.ID, &s.PaymentID, &s.ApplicationID, &s.State, &s.AmountMinor, &s.Currency, &s.Reference, &s.Description, &items,
		&s.CustomerEmail, &s.EmailLocked, &s.CustomerPhone, &s.Methods, &s.ReturnURL, &s.ExpiresAt, &s.CreatedAt, &s.UpdatedAt, &s.Method,
		&s.CardBrand, &s.CardLast4, &s.Failures, &s.BlockedUntil, &s.TransferBank, &s.TransferAccount,
		&s.ReceivedMinor, &s.ReturnedMinor, &s.PaidAt, &s.ClosedAt, &s.ReceiptState, &s.CustomerID, &s.SaveCard, &s.SaveRequested,
		&s.ExpMonth, &s.ExpYear, &s.SavedCardID, &s.Metadata)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	if e == nil {
		e = json.Unmarshal(items, &s.Items)
	}
	return s, e
}

// shown is a session as it is now: one past its time is expired, even before anything writes that down.
func shown(s Session, now time.Time) Session {
	if s.Open() && !now.Before(s.ExpiresAt) {
		s.State = "expired"
	}
	return s
}
func session(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (Session, error) {
	q := "select " + sessionColumns + " where s.tenant_id=$1 and s.mode='sandbox' and s.id=$2"
	if lock {
		q += " for update of s"
	}
	return scanSession(tx.QueryRow(ctx, q, tenant, id))
}

// CheckoutLink is what a customer's link opens.
type CheckoutLink struct{ Tenant, Session, Shop string }

func (l CheckoutLink) customer() identity.Principal {
	return identity.Principal{Issuer: "checkout", Subject: l.Session, Role: "customer", TenantID: l.Tenant}
}

// ValidCheckoutToken checks the form of a link's token before anything is looked up.
func ValidCheckoutToken(token string) bool {
	rest, ok := strings.CutPrefix(token, CheckoutPrefix)
	return ok && len(rest) == 52 && strings.Trim(rest, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

// OpenCheckout finds the session of a customer's link.
func (f Financial) OpenCheckout(ctx context.Context, token string) (l CheckoutLink, e error) {
	if !ValidCheckoutToken(token) {
		return l, ErrNotFound
	}
	e = f.Pool.QueryRow(ctx, "select tenant_id::text,session_id::text,shop from cufs.checkout_link($1)", Digest(token)).Scan(&l.Tenant, &l.Session, &l.Shop)
	if errors.Is(e, pgx.ErrNoRows) {
		return l, ErrNotFound
	}
	return l, e
}

// CreateCheckout starts a session and the payment it is for. link gives the token of a session's link.
func (f Financial) CreateCheckout(ctx context.Context, p identity.Principal, n checkout.New, key string, link func(string) string) (out Session, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	in, e := n.Normal()
	if e != nil {
		return out, false, ErrInvalid
	}
	data, _ := json.Marshal(n)
	h := sha256.Sum256(data)
	hash := hex.EncodeToString(h[:])
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// The record of the request names the session's payment, which leads to the session.
		var payment, id string
		e := tx.QueryRow(ctx, `insert into cufs.idempotency(tenant_id,mode,actor,operation,key,request_hash,resource_id)
    values($1,'sandbox',$2,'create_checkout',$3,$4,gen_random_uuid()) on conflict do nothing returning resource_id::text`, p.TenantID, Actor(p), key, hash).Scan(&payment)
		if errors.Is(e, pgx.ErrNoRows) {
			var old string
			if e = tx.QueryRow(ctx, `select request_hash,resource_id::text from cufs.idempotency where tenant_id=$1 and mode='sandbox' and actor=$2 and operation='create_checkout' and key=$3`, p.TenantID, Actor(p), key).Scan(&old, &payment); e != nil {
				return e
			}
			if old != hash {
				return ErrConflict
			}
			if e = tx.QueryRow(ctx, "select id::text from cufs.checkout_sessions where tenant_id=$1 and mode='sandbox' and payment_id=$2", p.TenantID, payment).Scan(&id); e != nil {
				return e
			}
			out, e = session(ctx, tx, p.TenantID, id, false)
			replay = true
			return e
		}
		if e != nil {
			return e
		}
		if e = tx.QueryRow(ctx, "select gen_random_uuid()::text").Scan(&id); e != nil {
			return e
		}
		reference := in.Reference
		if reference == "" {
			reference = financial.SystemReference("payment", payment)
		}
		if e = paymentAllowed(ctx, tx, p.TenantID, in.AmountMinor); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, `insert into cufs.intents(tenant_id,mode,id,kind,amount_minor,currency,reference,state,created_by,application_id,customer_id)
    values($1,'sandbox',$2,'payment',$3,$4,$5,'created',$6,nullif($7,'')::uuid,nullif($8,'')::uuid)`, p.TenantID, payment, in.AmountMinor, in.Currency, reference, Actor(p), in.ApplicationID, in.CustomerID)
		if isMissing(e) {
			return ErrNotFound
		}
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if e = f.event(ctx, tx, p, "intent.created", payment); e != nil {
			return e
		}
		items, _ := json.Marshal(n.Items)
		if n.Items == nil {
			items = []byte("[]")
		}
		_, e = tx.Exec(ctx, `insert into cufs.checkout_sessions(tenant_id,mode,id,payment_id,description,items,customer_email,email_locked,customer_phone,methods,return_url,expires_at,created_by,save_offered,metadata)
    values($1,'sandbox',$2,$3,nullif($4,''),$5,nullif($6,''),$6<>'',nullif($7,''),$8,$9,now()+make_interval(mins=>$10),$11,$12,nullif($13::jsonb,'null'::jsonb))`,
			p.TenantID, id, payment, n.Description, items, n.Customer.Email, n.Customer.Phone, n.Methods, n.ReturnURL, n.ExpiresIn, Actor(p), n.SaveCard, metadata(n.Metadata))
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "select cufs.add_checkout_link($1,$2,$3)", Digest(link(id)), p.TenantID, id); e != nil {
			return e
		}
		if e = f.event(ctx, tx, p, "checkout.created", id); e != nil {
			return e
		}
		out, e = session(ctx, tx, p.TenantID, id, false)
		return e
	})
	return
}

// CheckoutSessions lists a shop's sessions, newest first.
// metadata is what is stored: nothing when the shop gave none.
func metadata(raw json.RawMessage) *string {
	if len(raw) == 0 {
		return nil
	}
	s := string(raw)
	return &s
}

// CheckoutSessions lists the sessions, newest first; a reference finds the one session with it.
func (f Financial) CheckoutSessions(ctx context.Context, p identity.Principal, reference string, limit, offset int) (out []Session, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	out = []Session{}
	now := f.now()
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.checkout_sessions s join cufs.intents i on (i.tenant_id,i.mode,i.id)=(s.tenant_id,s.mode,s.payment_id) where s.tenant_id=$1 and s.mode='sandbox' and ($2='' or i.reference=$2)", p.TenantID, reference).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, "select "+sessionColumns+" where s.tenant_id=$1 and s.mode='sandbox' and ($2='' or i.reference=$2) order by s.created_at desc,s.id desc limit $3 offset $4", p.TenantID, reference, limit, offset)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			s, e := scanSession(rows)
			if e != nil {
				return e
			}
			out = append(out, shown(s, now))
		}
		return rows.Err()
	})
	return
}

// CheckoutSession is one session of the shop.
func (f Financial) CheckoutSession(ctx context.Context, p identity.Principal, id string) (out Session, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { var x error; out, x = session(ctx, tx, p.TenantID, id, false); return x })
	return shown(out, f.now()), e
}

// changing runs work on a locked session, after writing down that it expired if its time has passed.
func (f Financial) changing(ctx context.Context, p identity.Principal, id string, work func(pgx.Tx, *Session) error) (out Session, e error) {
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		s, e := session(ctx, tx, p.TenantID, id, true)
		if e != nil {
			return e
		}
		if s.Open() && !f.now().Before(s.ExpiresAt) {
			if e = f.close(ctx, tx, p, &s, "expired"); e != nil {
				return e
			}
		}
		if work != nil {
			if e = work(tx, &s); e != nil {
				return e
			}
		}
		out, e = session(ctx, tx, p.TenantID, id, false)
		return e
	})
	return
}

// close ends a session that was not paid. Any money already sent goes back in full, and the payment fails.
func (f Financial) close(ctx context.Context, tx pgx.Tx, p identity.Principal, s *Session, state string) error {
	_, e := tx.Exec(ctx, `update cufs.checkout_sessions set state=$3,closed_at=now(),updated_at=now(),returned_minor=received_minor
  where tenant_id=$1 and mode='sandbox' and id=$2`, p.TenantID, s.ID, state)
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "update cufs.intents set state='sandbox_failed',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 and state='created'", p.TenantID, s.PaymentID); e != nil {
		return e
	}
	if e = f.event(ctx, tx, p, "intent.sandbox_failed", s.PaymentID); e != nil {
		return e
	}
	now := f.now()
	s.State, s.ClosedAt = state, &now
	return f.event(ctx, tx, p, "checkout."+state, s.ID)
}

// pay closes a session as paid, books the payment and queues the customer's receipt.
func (f Financial) pay(ctx context.Context, tx pgx.Tx, p identity.Principal, s *Session, method, brand, last4 string) error {
	_, e := tx.Exec(ctx, `update cufs.checkout_sessions set state='paid',paid_at=now(),closed_at=now(),updated_at=now(),method=$3,
  card_brand=nullif($4,''),card_last4=nullif($5,''),receipt_state=case when customer_email is null then 'none' else 'queued' end
  where tenant_id=$1 and mode='sandbox' and id=$2`, p.TenantID, s.ID, method, brand, last4)
	if e != nil {
		return e
	}
	if _, e = f.confirm(ctx, tx, p, s.PaymentID, method); e != nil {
		return e
	}
	s.State = "paid"
	return f.event(ctx, tx, p, "checkout.paid", s.ID)
}

// CancelCheckout is the shop stopping a session that is not paid.
func (f Financial) CancelCheckout(ctx context.Context, p identity.Principal, id string) (Session, error) {
	if !p.Allows("create") {
		return Session{}, ErrForbidden
	}
	return f.changing(ctx, p, id, func(tx pgx.Tx, s *Session) error {
		if s.State == "cancelled" {
			return nil
		}
		if s.State == "paid" {
			return ErrAlreadyPaid
		}
		if !s.Open() {
			return ErrClosed
		}
		return f.close(ctx, tx, p, s, "cancelled")
	})
}

// SimulateTransfer pretends that the customer's bank sent money to the session's transfer account.
// Exact or more pays it, and more is returned; less waits for the rest; money for a closed session is returned.
func (f Financial) SimulateTransfer(ctx context.Context, p identity.Principal, id string, amount int64) (Session, error) {
	if !p.Allows("simulate") {
		return Session{}, ErrForbidden
	}
	if amount <= 0 || amount > financial.MaxAmountMinor {
		return Session{}, ErrInvalid
	}
	return f.changing(ctx, p, id, func(tx pgx.Tx, s *Session) error {
		if s.TransferAccount == "" {
			return ErrWrongStep
		}
		late := !s.Open() || s.State != "awaiting_transfer"
		returned := "returned_minor"
		if late { // too late, already paid, or the customer chose another way: all of it goes back
			returned = "returned_minor+$3"
		}
		_, e := tx.Exec(ctx, `update cufs.checkout_sessions set received_minor=received_minor+$3,returned_minor=`+returned+`,updated_at=now()
   where tenant_id=$1 and mode='sandbox' and id=$2`, p.TenantID, s.ID, amount)
		if e != nil || late {
			return e
		}
		if received := s.ReceivedMinor + amount; received >= s.AmountMinor {
			if _, e = tx.Exec(ctx, "update cufs.checkout_sessions set returned_minor=$3 where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, s.ID, received-s.AmountMinor); e != nil {
				return e
			}
			return f.pay(ctx, tx, p, s, "bank_transfer", "", "")
		}
		return nil
	})
}

// CustomerSimulateTransfer is the sandbox page's "Simulate the transfer": the customer's pretend bank sends what
// is still due, which pays the session. It exists because every session is a sandbox one; no real money can move.
func (f Financial) CustomerSimulateTransfer(ctx context.Context, l CheckoutLink) (Session, error) {
	return f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		switch {
		case s.State == "paid":
			return ErrAlreadyPaid
		case !s.Open():
			return ErrClosed
		case s.State != "awaiting_transfer" || s.TransferAccount == "":
			return ErrWrongStep
		}
		due := s.AmountMinor - s.ReceivedMinor
		if due <= 0 {
			return ErrWrongStep
		}
		_, e := tx.Exec(ctx, `update cufs.checkout_sessions set received_minor=received_minor+$3,updated_at=now()
   where tenant_id=$1 and mode='sandbox' and id=$2`, l.Tenant, s.ID, due)
		if e != nil {
			return e
		}
		return f.pay(ctx, tx, l.customer(), s, "bank_transfer", "", "")
	})
}

// The customer's side. Each step looks at the session as it is, under a lock, so two tabs never pay twice.

// ViewCheckout is the session for the customer's page.
func (f Financial) ViewCheckout(ctx context.Context, l CheckoutLink) (Session, error) {
	return f.changing(ctx, l.customer(), l.Session, nil)
}

// canPay checks what every way of paying needs.
func canPay(s *Session, method string, now time.Time) error {
	switch {
	case s.State == "paid":
		return ErrAlreadyPaid
	case !s.Open():
		return ErrClosed
	case !slices.Contains(s.Methods, method):
		return ErrMethod
	case s.CustomerEmail == "":
		return ErrEmailRequired
	case s.Blocked(now):
		return ErrBlocked
	}
	return nil
}

// SetCheckoutEmail is where the receipt goes, when the shop did not send it.
func (f Financial) SetCheckoutEmail(ctx context.Context, l CheckoutLink, email string) (Session, error) {
	if !checkout.ValidEmail(email) {
		return Session{}, ErrInvalid
	}
	return f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		if s.State == "paid" {
			return ErrAlreadyPaid
		}
		if !s.Open() {
			return ErrClosed
		}
		if s.EmailLocked || s.State != "open" {
			return ErrWrongStep
		}
		_, e := tx.Exec(ctx, "update cufs.checkout_sessions set customer_email=$3,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", l.Tenant, s.ID, email)
		return e
	})
}

// Attempt is what became of a try to pay.
type Attempt string

const (
	Paid        Attempt = "paid"
	Authorising Attempt = "authorising"
	Declined    Attempt = "declined"
	WrongCode   Attempt = "wrong_code"
	Blocked     Attempt = "blocked"
)

// failed counts a failed attempt, and blocks the session for a while after every few.
func (f Financial) failed(ctx context.Context, tx pgx.Tx, p identity.Principal, s *Session) (Attempt, error) {
	s.Failures++
	block := s.Failures%checkout.TriesPerBlock == 0
	_, e := tx.Exec(ctx, `update cufs.checkout_sessions set failures=failures+1,updated_at=now(),
  blocked_until=case when $3 then now()+make_interval(mins=>$4) else blocked_until end where tenant_id=$1 and mode='sandbox' and id=$2`,
		p.TenantID, s.ID, block, checkout.BlockMinutes)
	if e != nil || !block {
		return Declined, e
	}
	return Blocked, f.event(ctx, tx, p, "checkout.blocked", s.ID)
}

// CheckoutFailed counts an attempt that failed before it reached the session's card step, such as a card that is not a test card.
func (f Financial) CheckoutFailed(ctx context.Context, l CheckoutLink) (a Attempt, e error) {
	_, e = f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		if !s.Open() {
			a = Declined
			return nil
		}
		var x error
		a, x = f.failed(ctx, tx, l.customer(), s)
		return x
	})
	return
}

// PayByCard tries a checked test card. The card's number is not passed here: only what it does, its brand and last 4.
// The expiry and the choice to save are kept with the session, so that they are known when the bank's code is given.
func (f Financial) PayByCard(ctx context.Context, l CheckoutLink, card checkout.TestCard, last4 string, month, year int, save bool) (a Attempt, out Session, e error) {
	p := l.customer()
	out, e = f.changing(ctx, p, l.Session, func(tx pgx.Tx, s *Session) error {
		if e := canPay(s, "card", f.now()); e != nil {
			return e
		}
		if s.State != "open" && s.State != "authorising" {
			return ErrWrongStep
		}
		save = save && s.SaveCard && card.Outcome != checkout.Declined
		var e error
		if card.Outcome != checkout.Declined {
			if _, e = tx.Exec(ctx, `update cufs.checkout_sessions set save_requested=$3,card_exp_month=$4,card_exp_year=$5,updated_at=now()
    where tenant_id=$1 and mode='sandbox' and id=$2`, l.Tenant, s.ID, save, month, year); e != nil {
				return e
			}
			s.SaveRequested, s.ExpMonth, s.ExpYear = save, month, year
		}
		switch card.Outcome {
		case checkout.Approved:
			if a, e = Paid, f.pay(ctx, tx, p, s, "card", card.Brand, last4); e == nil {
				e = f.saveCard(ctx, tx, p, s, card, card.Brand, last4)
			}
		case checkout.AskBank:
			a = Authorising
			_, e = tx.Exec(ctx, `update cufs.checkout_sessions set state='authorising',method='card',card_brand=$3,card_last4=$4,updated_at=now()
    where tenant_id=$1 and mode='sandbox' and id=$2`, l.Tenant, s.ID, card.Brand, last4)
		default:
			a, e = f.failed(ctx, tx, p, s)
		}
		return e
	})
	return
}

// Authorise is the code that the customer's bank asked for. Sandbox banks take checkout.BankCode.
func (f Financial) Authorise(ctx context.Context, l CheckoutLink, code string) (a Attempt, out Session, e error) {
	p := l.customer()
	out, e = f.changing(ctx, p, l.Session, func(tx pgx.Tx, s *Session) error {
		if e := canPay(s, "card", f.now()); e != nil {
			return e
		}
		if s.State != "authorising" {
			return ErrWrongStep
		}
		var card checkout.TestCard
		for number, c := range checkout.TestCards {
			if c.Brand == s.CardBrand && strings.HasSuffix(number, s.CardLast4) {
				card = c
			}
		}
		if code == checkout.BankCode && card.Then == checkout.Approved {
			a = Paid
			brand, last4 := s.CardBrand, s.CardLast4
			if e := f.pay(ctx, tx, p, s, "card", brand, last4); e != nil {
				return e
			}
			return f.saveCard(ctx, tx, p, s, card, brand, last4)
		}
		var e error
		if a, e = f.failed(ctx, tx, p, s); e != nil {
			return e
		}
		if code == checkout.BankCode { // the bank said no: the customer may choose again
			_, e = tx.Exec(ctx, `update cufs.checkout_sessions set state='open',card_brand=null,card_last4=null,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2`, l.Tenant, s.ID)
		} else if a == Declined {
			a = WrongCode
		}
		return e
	})
	return
}

// PayByTransfer gives the customer an account to send the exact amount to, open for checkout.TransferMinutes.
func (f Financial) PayByTransfer(ctx context.Context, l CheckoutLink) (Session, error) {
	return f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		if s.State == "awaiting_transfer" {
			return nil
		}
		if e := canPay(s, "bank_transfer", f.now()); e != nil && !errors.Is(e, ErrBlocked) { // card failures do not stop a transfer
			return e
		}
		if s.State != "open" {
			return ErrWrongStep
		}
		_, e := tx.Exec(ctx, `update cufs.checkout_sessions set state='awaiting_transfer',method='bank_transfer',transfer_bank=$3,transfer_account=$4,
   card_brand=null,card_last4=null,expires_at=greatest(expires_at,now()+make_interval(mins=>$5)),updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2`,
			l.Tenant, s.ID, checkout.TransferBank, checkout.TransferAccount(s.ID), checkout.TransferMinutes)
		return e
	})
}

// ChooseAgain goes back to the list of ways to pay, from a bank's code or a transfer that has not started.
func (f Financial) ChooseAgain(ctx context.Context, l CheckoutLink) (Session, error) {
	return f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		switch {
		case s.State == "paid":
			return ErrAlreadyPaid
		case !s.Open():
			return ErrClosed
		case s.State == "open":
			return nil
		case s.State == "awaiting_transfer" && s.ReceivedMinor > 0: // money is on its way: it must be finished or returned
			return ErrWrongStep
		}
		_, e := tx.Exec(ctx, `update cufs.checkout_sessions set state='open',card_brand=null,card_last4=null,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2`, l.Tenant, s.ID)
		return e
	})
}

// CustomerCancel is the customer leaving without paying.
func (f Financial) CustomerCancel(ctx context.Context, l CheckoutLink) (Session, error) {
	p := l.customer()
	return f.changing(ctx, p, l.Session, func(tx pgx.Tx, s *Session) error {
		switch {
		case s.State == "paid":
			return ErrAlreadyPaid
		case s.State == "cancelled":
			return nil
		case !s.Open():
			return ErrClosed
		}
		return f.close(ctx, tx, p, s, "cancelled")
	})
}

// isCheckoutPayment is true for a payment that only its checkout session may confirm or fail.
func isCheckoutPayment(ctx context.Context, tx pgx.Tx, tenant, id string) (yes bool, e error) {
	e = tx.QueryRow(ctx, "select exists(select 1 from cufs.checkout_sessions where tenant_id=$1 and mode='sandbox' and payment_id=$2)", tenant, id).Scan(&yes)
	return
}
