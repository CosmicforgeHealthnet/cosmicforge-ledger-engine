package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// savedCard pays a checkout that keeps the card, which ends in December 2030.
func (x fixture) savedCard() store.SavedCard {
	x.t.Helper()
	var customer string
	if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "insert into cufs.customers(tenant_id,mode,reference) values($1,'sandbox',$2) returning id::text", x.ID, "buyer:"+testdb.Key()).Scan(&customer)
	}); e != nil {
		x.t.Fatal(e)
	}
	link := testdb.Steps().CheckoutToken
	s, _, e := x.f.CreateCheckout(ctx, x.As("maker"), checkout.New{AmountMinor: 5000, ReturnURL: "https://shop.example/done", CustomerID: customer, SaveCard: true,
		Customer: checkout.Customer{Email: "buyer@example.com"}}, testdb.Key(), link)
	if e != nil {
		x.t.Fatal(e)
	}
	l, e := x.f.OpenCheckout(ctx, link(s.ID))
	if e != nil {
		x.t.Fatal(e)
	}
	if _, _, e = x.f.PayByCard(ctx, l, checkout.TestCards["4111111111111111"], "1111", 12, 2030, true); e != nil {
		x.t.Fatal(e)
	}
	cards, _, e := x.f.SavedCards(ctx, x.As("auditor"), store.CardFilter{Customer: customer, Limit: 10})
	if e != nil || len(cards) != 1 {
		x.t.Fatal(cards, e)
	}
	return cards[0]
}

func TestSavedCardExpires(t *testing.T) {
	x := setup(t)
	c := x.savedCard()
	charge := store.Charge{AmountMinor: 100, Currency: "NGN"}
	end := time.Date(2030, 12, 31, 22, 59, 0, 0, time.UTC) // a minute before midnight in Lagos
	x.f.Now = func() time.Time { return end }
	if i, _, e := x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, charge, testdb.Key()); e != nil || i.State != "sandbox_confirmed" || i.CardID != c.ID {
		t.Fatalf("%+v %v", i, e)
	}
	x.f.Now = func() time.Time { return end.Add(time.Minute) }
	_, _, e := x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, charge, testdb.Key())
	wantErr(t, e, store.ErrCardExpired)
	_, _, e = x.f.ChargeSavedCard(ctx, x.As("auditor"), c.ID, charge, testdb.Key())
	wantErr(t, e, store.ErrForbidden)
	_, e = x.f.RemoveSavedCard(ctx, x.As("auditor"), c.ID)
	wantErr(t, e, store.ErrForbidden)
}

func TestSavedCardRules(t *testing.T) {
	x := setup(t)
	c := x.savedCard()
	// The database keeps a saved card as it was, and only one card per session.
	for _, q := range []string{
		"update cufs.saved_cards set last4='9999' where tenant_id=$1 and id=$2",
		"update cufs.saved_cards set exp_year=2040 where tenant_id=$1 and id=$2",
		"update cufs.saved_cards set later='approve' where tenant_id=$1 and id=$2",
		"insert into cufs.saved_cards(tenant_id,mode,customer_id,session_id,brand,last4,exp_month,exp_year,later) select tenant_id,mode,customer_id,session_id,brand,last4,exp_month,exp_year,later from cufs.saved_cards where tenant_id=$1 and id=$2",
		"update cufs.checkout_sessions set saved_card_id=null where tenant_id=$1 and saved_card_id=$2",
	} {
		if e := x.exec(x.migrator, q, x.ID, c.ID); e == nil {
			t.Fatal("allowed:", q)
		}
	}
	if e := x.exec(x.api, "delete from cufs.saved_cards where tenant_id=$1 and id=$2", x.ID, c.ID); e == nil {
		t.Fatal("a saved card is never deleted")
	}
	// A card is charged only for its own customer.
	if e := x.exec(x.migrator, `insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,channel,card_id)
  values($1,'sandbox','payment',100,'NGN',$3,'created','test','card',$2::uuid)`, x.ID, c.ID, testdb.Key()); e == nil {
		t.Fatal("a card was charged with no customer")
	}
	removed, e := x.f.RemoveSavedCard(ctx, x.As("owner"), c.ID)
	if e != nil || removed.State != "removed" {
		t.Fatalf("%+v %v", removed, e)
	}
	if e := x.exec(x.migrator, "update cufs.saved_cards set state='active',removed_by=null,removed_at=null where tenant_id=$1 and id=$2", x.ID, c.ID); e == nil {
		t.Fatal("a removed card came back")
	}
}
