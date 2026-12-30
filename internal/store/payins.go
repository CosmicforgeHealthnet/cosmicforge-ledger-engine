package store

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/jackc/pgx/v5"
)

// Money that comes in, in three steps: write down who is asked, ask, write down the answer. Nothing is locked while a provider
// thinks. Without an answer the payment stays pending, a second try is refused, and ResolveCharges asks until somebody knows.

const (
	// cardPatience is how long a provider may take while a customer waits.
	cardPatience = 8 * time.Second
	// A charge that the provider does not know may still be on its way for this long.
	neverCame = time.Minute
)

// cardTry is what finishing a card payment later needs. It never holds the number.
type cardTry struct {
	Session string `json:"session,omitempty"`
	Card    string `json:"card"`
	Brand   string `json:"brand,omitempty"`
	Last4   string `json:"last4,omitempty"`
	Month   int    `json:"month,omitempty"`
	Year    int    `json:"year,omitempty"`
	Save    bool   `json:"save,omitempty"`
	Saved   bool   `json:"saved,omitempty"`
}

func (f Financial) takeCharge(ctx context.Context, tx pgx.Tx, c provider.Charge, bound string, t cardTry) (code string, e error) {
	details, _ := json.Marshal(t)
	known := provider.Knows(f.providers(), func(p provider.Provider) bool { return p.Cards != nil })
	e = tx.QueryRow(ctx, "select provider from cufs.take_provider($1,$2,$3,$4,$5,$6,nullif($7,''),$8,false,$9,$10)",
		c.ShopID, c.Key, provider.Card, c.Currency, c.AmountMinor, c.PaymentID, bound, known, digest(c), string(details)).Scan(&code)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNoProvider
	}
	if isUnique(e) {
		e = ErrPending
	}
	return
}

// asks puts a question to a provider. problem means that no usable answer came.
func (f Financial) asks(ctx context.Context, code string, question func(context.Context, provider.CardTaker) (provider.Collected, error)) (out provider.Collected, problem bool) {
	taker := provider.Find(f.providers(), code).Cards
	if taker == nil {
		return provider.Collected{}, true
	}
	ask, cancel := context.WithTimeout(ctx, cardPatience)
	defer cancel()
	out, e := question(ask, taker)
	if e != nil || (out.Final() && out.Provider != code) {
		return provider.Collected{}, true
	}
	return out, false
}

func outcomeOf(a provider.Collected) string {
	if a.NeedsCode || a.WrongCode {
		return "code"
	}
	return ""
}

// reopen takes a session back to the list of ways to pay.
func (f Financial) reopen(ctx context.Context, tx pgx.Tx, tenant string, s *Session) error {
	if _, e := tx.Exec(ctx, "select cufs.abandon_charge($1,$2)", tenant, s.PaymentID); e != nil {
		return e
	}
	_, e := tx.Exec(ctx, "update cufs.checkout_sessions set state='open',card_brand=null,card_last4=null,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", tenant, s.ID)
	if e == nil {
		s.State, s.CardBrand, s.CardLast4 = "open", "", ""
	}
	return e
}

// PayByCard tries a checked test card. The card's number is not passed here: only its brand and last 4, which name it at the provider.
func (f Financial) PayByCard(ctx context.Context, l CheckoutLink, card checkout.TestCard, last4 string, month, year int, save bool) (a Attempt, out Session, e error) {
	var c provider.Charge
	var code string
	t := cardTry{Session: l.Session, Card: provider.TestCardName(card.Brand, last4), Brand: card.Brand, Last4: last4, Month: month, Year: year}
	if _, e = f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		if e := canPay(s, "card", f.now()); e != nil {
			return e
		}
		if s.State != "open" && s.State != "authorising" {
			return ErrWrongStep
		}
		if s.State == "authorising" { // another card instead of the code for the last one
			if e := f.reopen(ctx, tx, l.Tenant, s); e != nil {
				return e
			}
		}
		t.Save = save && s.SaveCard
		c = provider.Charge{ShopID: l.Tenant, PaymentID: s.PaymentID, Key: rand.Text(), Currency: s.Currency, AmountMinor: s.AmountMinor, Card: t.Card}
		var e error
		code, e = f.takeCharge(ctx, tx, c, "", t)
		return e
	}); e != nil {
		return
	}
	answer, problem := f.asks(ctx, code, func(ctx context.Context, p provider.CardTaker) (provider.Collected, error) { return p.Charge(ctx, c) })
	return f.settle(ctx, l.customer(), c, t, code, true, problem, answer)
}

// Authorise is the code that the customer's bank asked for. Sandbox banks take checkout.BankCode.
func (f Financial) Authorise(ctx context.Context, l CheckoutLink, given string) (a Attempt, out Session, e error) {
	var c provider.Charge
	var code string
	var t cardTry
	if _, e = f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		if e := canPay(s, "card", f.now()); e != nil {
			return e
		}
		if s.State != "authorising" {
			return ErrWrongStep
		}
		c = provider.Charge{ShopID: l.Tenant, PaymentID: s.PaymentID, Currency: s.Currency, AmountMinor: s.AmountMinor}
		var details []byte
		e := tx.QueryRow(ctx, "select key,provider,details from cufs.resume_charge($1,$2)", l.Tenant, s.PaymentID).Scan(&c.Key, &code, &details)
		if errors.Is(e, pgx.ErrNoRows) { // the release before this one asked for the code, and kept no record of it
			t = cardTry{Session: s.ID, Card: provider.TestCardName(s.CardBrand, s.CardLast4), Brand: s.CardBrand, Last4: s.CardLast4, Month: s.ExpMonth, Year: s.ExpYear, Save: s.SaveRequested}
			c.Key, c.Card = rand.Text(), t.Card
			code, e = f.takeCharge(ctx, tx, c, "", t)
			return e
		}
		if e == nil {
			e = json.Unmarshal(details, &t)
		}
		c.Card = t.Card
		return e
	}); e != nil {
		return
	}
	answer, problem := f.asks(ctx, code, func(ctx context.Context, p provider.CardTaker) (provider.Collected, error) {
		return p.GiveCode(ctx, c, given)
	})
	return f.settle(ctx, l.customer(), c, t, code, true, problem, answer)
}

// settle writes down what the provider said about a card in a checkout, and does what follows from it, all or none.
func (f Financial) settle(ctx context.Context, p identity.Principal, c provider.Charge, t cardTry, code string, sent, problem bool, answer provider.Collected) (a Attempt, out Session, e error) {
	// The money may have been taken, so this is written down even when the customer has left.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	out, e = f.changing(ctx, p, t.Session, func(tx pgx.Tx, s *Session) error {
		news, e := note(ctx, tx, c.ShopID, c.Key, code, sent, problem, answer.Evidence, outcomeOf(answer))
		if e != nil {
			return e
		}
		if !news { // somebody else heard the answer first
			switch a = Declined; {
			case s.State == "paid":
				a = Paid
			case s.State == "authorising":
				a = Authorising
			}
			return nil
		}
		if answer.NeedsCode || answer.Outcome == provider.Succeeded {
			if _, e = tx.Exec(ctx, `update cufs.checkout_sessions set save_requested=$3,card_exp_month=$4,card_exp_year=$5,updated_at=now()
    where tenant_id=$1 and mode='sandbox' and id=$2`, c.ShopID, s.ID, t.Save, t.Month, t.Year); e != nil {
				return e
			}
			s.SaveRequested, s.ExpMonth, s.ExpYear = t.Save, t.Month, t.Year
		}
		switch {
		case answer.NeedsCode:
			a = Authorising
			_, e = tx.Exec(ctx, `update cufs.checkout_sessions set state='authorising',method='card',card_brand=$3,card_last4=$4,updated_at=now()
    where tenant_id=$1 and mode='sandbox' and id=$2`, c.ShopID, s.ID, t.Brand, t.Last4)
		case answer.WrongCode:
			if a, e = f.failed(ctx, tx, p, s); a == Declined {
				a = WrongCode
			}
		case !answer.Final():
			a = Pending
		case answer.Outcome == provider.Succeeded:
			if a, e = Paid, f.pay(ctx, tx, p, s, "card", t.Brand, t.Last4); e == nil {
				e = f.saveCard(ctx, tx, p, s, code, answer.Keep, t.Brand, t.Last4)
			}
		default:
			if a, e = f.failed(ctx, tx, p, s); e == nil && s.State == "authorising" { // the bank said no: the customer may choose again
				e = f.reopen(ctx, tx, c.ShopID, s)
			}
		}
		return e
	})
	return
}

// settleSaved does the same for a card that the shop charged with no customer there.
func (f Financial) settleSaved(ctx context.Context, p identity.Principal, c provider.Charge, code string, sent, problem bool, answer provider.Collected) (out financial.Intent, replay bool, e error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	e = Scoped(ctx, f.Pool, c.ShopID, func(tx pgx.Tx) error {
		news, e := note(ctx, tx, c.ShopID, c.Key, code, sent, problem, answer.Evidence, "")
		if e != nil {
			return e
		}
		switch {
		case news && answer.Final() && answer.Outcome == provider.Succeeded:
			out, e = f.confirm(ctx, tx, p, c.PaymentID, "card")
			return e
		case news && answer.Final():
			if out, e = scan(tx.QueryRow(ctx, "update cufs.intents set state='sandbox_failed',updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 returning "+intentColumns, c.ShopID, c.PaymentID)); e != nil {
				return e
			}
			return f.event(ctx, tx, p, "intent.sandbox_failed", c.PaymentID)
		}
		out, e = get(ctx, tx, c.ShopID, c.PaymentID, false)
		return e
	})
	return
}

// ResolveCharges asks about card payments without an answer, and finishes those that have one now. Any number of programs
// may do this at the same time. It gives back how many it asked about.
func (f Financial) ResolveCharges(ctx context.Context) (int, error) {
	type due struct {
		Shop, Payment, Key, Provider string
		Amount                       int64
		Currency                     string
		Details                      []byte
		Sent                         time.Time
	}
	rows, e := f.Pool.Query(ctx, "select shop::text,payment::text,key,provider,amount_minor,currency,details,sent_at from cufs.due_charges(20)")
	if e != nil {
		return 0, e
	}
	all, e := pgx.CollectRows(rows, pgx.RowToStructByPos[due])
	if e != nil {
		return 0, e
	}
	var problems []error
	for _, d := range all {
		var t cardTry
		if e = json.Unmarshal(d.Details, &t); e != nil {
			problems = append(problems, e)
			continue
		}
		c := provider.Charge{ShopID: d.Shop, PaymentID: d.Payment, Key: d.Key, Currency: d.Currency, AmountMinor: d.Amount, Card: t.Card, Saved: t.Saved}
		answer, problem := f.asks(ctx, d.Provider, func(ctx context.Context, p provider.CardTaker) (provider.Collected, error) {
			return p.VerifyCharge(ctx, c)
		})
		if answer.Outcome == provider.NotFound && time.Since(d.Sent) > neverCame {
			answer.Evidence = provider.Evidence{Provider: d.Provider, Outcome: provider.Failed, Reason: "It never reached the provider"}
		}
		if t.Saved {
			_, _, e = f.settleSaved(ctx, identity.Principal{Issuer: "provider", Subject: d.Provider, TenantID: d.Shop}, c, d.Provider, false, problem, answer)
		} else {
			_, _, e = f.settle(ctx, CheckoutLink{Tenant: d.Shop, Session: t.Session}.customer(), c, t, d.Provider, false, problem, answer)
		}
		problems = append(problems, e)
	}
	return len(all), errors.Join(problems...)
}

// PayByTransfer gives the customer an account to send the exact amount to, open for checkout.TransferMinutes.
func (f Financial) PayByTransfer(ctx context.Context, l CheckoutLink) (Session, error) {
	may := func(s *Session) error {
		if e := canPay(s, "bank_transfer", f.now()); e != nil && !errors.Is(e, ErrBlocked) { // card failures do not stop a transfer
			return e
		}
		if s.State != "open" {
			return ErrWrongStep
		}
		return nil
	}
	s, e := f.changing(ctx, l.customer(), l.Session, func(_ pgx.Tx, s *Session) error {
		if s.State == "awaiting_transfer" {
			return nil
		}
		return may(s)
	})
	if e != nil || s.State == "awaiting_transfer" {
		return s, e
	}
	// An address moves no money, so it is asked for first. A session keeps the one it has.
	code, to := "", provider.Address{Bank: s.TransferBank, Number: s.TransferAccount}
	if to.Number == "" {
		if code, to, e = f.address(ctx, l.Tenant, s); e != nil {
			return Session{}, e
		}
	}
	return f.changing(ctx, l.customer(), l.Session, func(tx pgx.Tx, s *Session) error {
		if s.State == "awaiting_transfer" {
			return nil
		}
		if e := may(s); e != nil {
			return e
		}
		if code != "" && s.TransferAccount == "" {
			r := provider.Request{ShopID: l.Tenant, IdempotencyKey: s.ID, Capability: provider.Receive, Currency: s.Currency, AmountMinor: s.AmountMinor, PaymentID: s.PaymentID}
			var by string
			if e := tx.QueryRow(ctx, "select provider from cufs.take_provider($1,$2,$3,$4,$5,$6,$7,$8,false,$9,'{}')", r.ShopID, r.IdempotencyKey, r.Capability, r.Currency, r.AmountMinor, r.PaymentID, code, []string{code}, digest(r)).Scan(&by); errors.Is(e, pgx.ErrNoRows) {
				return ErrNoProvider
			} else if e != nil {
				return e
			}
			if _, e := note(ctx, tx, r.ShopID, r.IdempotencyKey, code, true, false, provider.Evidence{Provider: code, Reference: to.Number, Outcome: provider.Succeeded}, ""); e != nil {
				return e
			}
		}
		_, e := tx.Exec(ctx, `update cufs.checkout_sessions set state='awaiting_transfer',method='bank_transfer',transfer_bank=$3,transfer_account=$4,
   card_brand=null,card_last4=null,expires_at=greatest(expires_at,now()+make_interval(mins=>$5)),updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2`,
			l.Tenant, s.ID, to.Bank, to.Number, checkout.TransferMinutes)
		return e
	})
}

// address gets a bank account to send money to, from the first provider that answers.
func (f Financial) address(ctx context.Context, shop string, s Session) (string, provider.Address, error) {
	rows, e := f.Pool.Query(ctx, "select * from cufs.usable_providers($1,$2,$3,$4,null)", provider.Receive, s.Currency, s.AmountMinor, provider.Knows(f.providers(), func(p provider.Provider) bool { return p.In != nil }))
	if e != nil {
		return "", provider.Address{}, e
	}
	codes, e := pgx.CollectRows(rows, pgx.RowTo[string])
	if e != nil {
		return "", provider.Address{}, e
	}
	for _, code := range codes {
		ask, cancel := context.WithTimeout(ctx, cardPatience/2)
		to, e := provider.Find(f.providers(), code).In.Address(ask, shop, s.ID)
		cancel()
		if e == nil {
			return code, to, nil
		}
		if _, e = f.Pool.Exec(ctx, "select cufs.note_health($1,$2,true,true)", code, provider.Receive); e != nil {
			return "", provider.Address{}, e
		}
	}
	return "", provider.Address{}, ErrNoProvider
}
