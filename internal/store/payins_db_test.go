package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

const (
	latePaid     = "4000000000000259"
	lateDeclined = "4000000000000267"
)

// opened is a new checkout of ₦50.00.
func (x fixture) opened() (store.CheckoutLink, store.Session) {
	x.t.Helper()
	link := testdb.Steps().CheckoutToken
	s, _, e := x.f.CreateCheckout(ctx, x.As("maker"), checkout.New{AmountMinor: 5000, ReturnURL: "https://shop.example/done", Customer: checkout.Customer{Email: "buyer@example.com"}}, testdb.Key(), link)
	if e != nil {
		x.t.Fatal(e)
	}
	l, e := x.f.OpenCheckout(ctx, link(s.ID))
	if e != nil {
		x.t.Fatal(e)
	}
	return l, s
}
func (x fixture) card(l store.CheckoutLink, number string) (store.Attempt, store.Session, error) {
	return x.f.PayByCard(ctx, l, checkout.TestCards[number], number[len(number)-4:], 12, 2030, false)
}

// resolve lets the API look for answers, as if the time to ask had come.
func (x fixture) resolve() {
	x.t.Helper()
	if _, e := x.migrator.Exec(ctx, "update cufs.provider_requests set next_ask_at=now()-interval '1 day' where shop_id=$1 and state='open'", x.ID); e != nil {
		x.t.Fatal(e)
	}
	if _, e := x.f.ResolveCharges(ctx); e != nil {
		x.t.Fatal(e)
	}
}

func TestAPaymentWithoutAnAnswer(t *testing.T) {
	x := setup(t)
	for number, want := range map[string]string{latePaid: "paid", lateDeclined: "open"} {
		l, s := x.opened()
		a, got, e := x.card(l, number)
		if e != nil || a != store.Pending || !got.Pending || got.State != "open" {
			t.Fatal(a, got, e)
		}
		// Nobody can pay again, go another way or give up while the money may have been taken.
		_, _, e = x.card(l, "4111111111111111")
		wantErr(t, e, store.ErrPending)
		_, e = x.f.PayByTransfer(ctx, l)
		wantErr(t, e, store.ErrPending)
		_, e = x.f.CustomerCancel(ctx, l)
		wantErr(t, e, store.ErrPending)
		_, e = x.f.CancelCheckout(ctx, x.As("owner"), s.ID)
		wantErr(t, e, store.ErrPending)
		_, e = x.f.FailSandbox(ctx, x.As("sandbox_operator"), s.PaymentID)
		if e == nil {
			t.Fatal("decided without an answer")
		}
		// Its time may run out meanwhile.
		if e = x.exec(x.migrator, "update cufs.checkout_sessions set expires_at=now()-interval '1 minute' where id=$1", s.ID); e != nil {
			t.Fatal(e)
		}
		if got, e = x.f.ViewCheckout(ctx, l); e != nil || got.State != "open" {
			t.Fatal(got.State, e)
		}
		if want == "open" {
			if e = x.exec(x.migrator, "update cufs.checkout_sessions set expires_at=now()+interval '1 hour' where id=$1", s.ID); e != nil {
				t.Fatal(e)
			}
		}
		x.resolve()
		x.resolve()
		if got, e = x.f.ViewCheckout(ctx, l); e != nil || got.State != want || got.Pending {
			t.Fatal(got, e)
		}
		booked := map[string]int{"paid": 2, "open": 0}[want]
		if n := len(x.booked(s.PaymentID)); n != booked {
			t.Fatal("entries", n)
		}
		if want == "open" { // the customer may try again
			if a, _, e = x.card(l, "4111111111111111"); e != nil || a != store.Paid {
				t.Fatal(a, e)
			}
		}
	}
}

// taker is a provider whose answers the test decides. It counts how often it was asked for money.
type taker struct {
	sync.Mutex
	code            string
	charges         int
	charge, verify  func(provider.Charge) (provider.Collected, error)
	holder, address error
}

func (k *taker) Charge(_ context.Context, c provider.Charge) (provider.Collected, error) {
	k.Lock()
	defer k.Unlock()
	k.charges++
	return k.charge(c)
}
func (k *taker) GiveCode(ctx context.Context, c provider.Charge, _ string) (provider.Collected, error) {
	return k.Charge(ctx, c)
}
func (k *taker) VerifyCharge(_ context.Context, c provider.Charge) (provider.Collected, error) {
	return k.verify(c)
}
func (k *taker) Address(context.Context, string, string) (provider.Address, error) {
	return provider.Address{Bank: "Bank of " + k.code, Number: "0000000001"}, k.address
}
func (k *taker) Holder(context.Context, banks.Bank, string) (string, error) {
	return "ADA " + k.code, k.holder
}

func (k *taker) took(c provider.Charge) (provider.Collected, error) {
	return provider.Collected{Evidence: provider.Evidence{Provider: k.code, Reference: k.code + c.Key, Outcome: provider.Succeeded}, Keep: "approve"}, nil
}
func lost(provider.Charge) (provider.Collected, error) {
	return provider.Collected{}, errors.New("connection reset")
}

// with gives the shop two providers of this test only.
func (x fixture) with(codes ...string) (fixture, []*taker) {
	x.t.Helper()
	var all []*taker
	x.f.Providers = nil
	rank := map[string]int{"pay_a": 910, "pay_b": 911, "leaving": 909, "unused": 913}
	for _, code := range codes {
		k := &taker{code: code}
		k.charge, k.verify = k.took, k.took
		all = append(all, k)
		x.f.Providers = append(x.f.Providers, provider.Provider{Code: code, Cards: k, In: k, Names: k})
		for _, q := range []string{"insert into cufs.providers(code,name,rank) values($1,'Test',$2) on conflict(code) do update set state='active'",
			"insert into cufs.provider_capabilities(provider,capability,currency) select $1,c,'NGN' from unnest(array['card','receive','account_name']) c where $2>0 on conflict do nothing",
			"delete from cufs.provider_health where provider=$1 and $2>0"} {
			if _, e := x.migrator.Exec(ctx, q, code, rank[code]); e != nil {
				x.t.Fatal(e)
			}
		}
	}
	return x, all
}

func TestACardIsAskedOnce(t *testing.T) {
	x, k := setup(t).with("pay_a", "pay_b")
	l, s := x.opened()
	hold := make(chan struct{})
	k[0].charge = func(c provider.Charge) (provider.Collected, error) { <-hold; return k[0].took(c) }
	paid, refused := 0, 0
	var mu sync.Mutex
	race(func(i int) error {
		a, _, e := x.card(l, "4111111111111111")
		mu.Lock()
		defer mu.Unlock()
		if e == nil && a == store.Paid {
			paid++
		} else if errors.Is(e, store.ErrPending) {
			if refused++; refused == parallel-1 {
				close(hold)
			}
		} else {
			t.Error(a, e)
		}
		return nil
	})
	if paid != 1 || k[0].charges != 1 || k[1].charges != 0 || len(x.booked(s.PaymentID)) != 2 {
		t.Fatal(paid, k[0].charges, k[1].charges)
	}
}

func TestALostAnswerIsFoundAtTheSameProvider(t *testing.T) {
	x, k := setup(t).with("pay_a", "pay_b")
	l, s := x.opened()
	k[0].charge, k[0].verify = lost, lost
	if a, _, e := x.card(l, "4111111111111111"); e != nil || a != store.Pending {
		t.Fatal(a, e)
	}
	x.resolve()
	k[0].verify = k[0].took
	x.resolve()
	if got, e := x.f.ViewCheckout(ctx, l); e != nil || got.State != "paid" || k[0].charges != 1 || k[1].charges != 0 || len(x.booked(s.PaymentID)) != 2 {
		t.Fatal(got.State, e, k[0].charges, k[1].charges)
	}
}

// A refusal is clear, and so is a charge that never came: the next try is a new one, and may go anywhere.
func TestAChargeThatNeverCame(t *testing.T) {
	x, k := setup(t).with("pay_a", "pay_b")
	l, _ := x.opened()
	k[0].charge = lost
	k[0].verify = func(provider.Charge) (provider.Collected, error) {
		return provider.Collected{Evidence: provider.Evidence{Provider: "pay_a", Outcome: provider.NotFound}}, nil
	}
	if a, _, e := x.card(l, "4111111111111111"); e != nil || a != store.Pending {
		t.Fatal(a, e)
	}
	x.resolve() // it may still be on its way
	if got, _ := x.f.ViewCheckout(ctx, l); !got.Pending {
		t.Fatal("given up too early")
	}
	if _, e := x.migrator.Exec(ctx, "update cufs.provider_requests set sent_at=now()-interval '2 minutes' where shop_id=$1", x.ID); e != nil {
		t.Fatal(e)
	}
	x.resolve()
	if _, e := x.migrator.Exec(ctx, "update cufs.providers set state='draining' where code='pay_a'"); e != nil {
		t.Fatal(e)
	}
	if a, _, e := x.card(l, "4111111111111111"); e != nil || a != store.Paid || k[1].charges != 1 {
		t.Fatal(a, e, k[1].charges)
	}
	// Nobody left: nothing is written down and nothing is asked.
	if _, e := x.migrator.Exec(ctx, "update cufs.providers set state='draining' where code='pay_b'"); e != nil {
		t.Fatal(e)
	}
	l, _ = x.opened()
	_, _, e := x.card(l, "4111111111111111")
	wantErr(t, e, store.ErrNoProvider)
	_, e = x.f.PayByTransfer(ctx, l)
	wantErr(t, e, store.ErrNoProvider)
	if got, e := x.f.ViewCheckout(ctx, l); e != nil || got.Pending || got.State != "open" {
		t.Fatal(got, e)
	}
}

func TestASavedCardStaysWithItsProvider(t *testing.T) {
	x, k := setup(t).with("pay_a", "pay_b")
	c := x.savedCard()
	charge := store.Charge{AmountMinor: 4000, Currency: "NGN"}
	k[0].charge, k[0].verify = lost, lost
	key := testdb.Key()
	i, _, e := x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, charge, key)
	if e != nil || i.State != "created" {
		t.Fatal(i, e)
	}
	if again, replay, e := x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, charge, key); e != nil || !replay || again.ID != i.ID {
		t.Fatal(again, replay, e)
	}
	_, e = x.f.ConfirmSandbox(ctx, x.As("sandbox_operator"), i.ID)
	if !store.IsPending(e) {
		t.Fatal(e)
	}
	k[0].verify = k[0].took
	x.resolve()
	if x.wantState(i.ID, "sandbox_confirmed"); len(x.booked(i.ID)) != 2 {
		t.Fatal(x.booked(i.ID))
	}
	if _, e = x.migrator.Exec(ctx, "update cufs.providers set state='stopped' where code='pay_a'"); e != nil {
		t.Fatal(e)
	}
	_, _, e = x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, charge, testdb.Key())
	wantErr(t, e, store.ErrNoProvider)
	if k[1].charges != 0 {
		t.Fatal("another provider was asked for a card it does not have")
	}
}

func TestTransferAddressesAndNamesHaveAStandIn(t *testing.T) {
	x, k := setup(t).with("pay_a", "pay_b")
	k[0].address, k[0].holder = errors.New("timeout"), errors.New("timeout")
	l, s := x.opened()
	got, e := x.f.PayByTransfer(ctx, l)
	if e != nil || got.State != "awaiting_transfer" || got.TransferBank != "Bank of pay_b" {
		t.Fatal(got, e)
	}
	// Going back and forth keeps the number: the customer may have written it down.
	k[0].address = nil
	if _, e = x.f.ChooseAgain(ctx, l); e != nil {
		t.Fatal(e)
	}
	if got, e = x.f.PayByTransfer(ctx, l); e != nil || got.TransferBank != "Bank of pay_b" {
		t.Fatal(got, e)
	}
	if got, e = x.f.CustomerSimulateTransfer(ctx, l); e != nil || got.State != "paid" {
		t.Fatal(got, e)
	}
	var by string
	if e = x.migrator.QueryRow(ctx, "select cufs.bound_provider($1,'refund',$2,null)", x.ID, s.PaymentID).Scan(&by); e != nil || by != "pay_b" {
		t.Fatal("the refund goes to whoever took the payment", by, e)
	}
	if name, e := x.f.AccountHolder(ctx, banks.List[0], "0123456789"); e != nil || name != "ADA pay_b" {
		t.Fatal(name, e)
	}
	k[1].holder = banks.ErrNotFound // an answer, not a problem
	_, e = x.f.AccountHolder(ctx, banks.List[0], "0123456789")
	wantErr(t, e, banks.ErrNotFound)
	k[1].holder = errors.New("timeout")
	_, e = x.f.AccountHolder(ctx, banks.List[0], "0123456789")
	wantErr(t, e, banks.ErrUnavailable)
}

func TestAProviderLeavesOnlyWhenNothingDependsOnIt(t *testing.T) {
	x, _ := setup(t).with("leaving", "pay_b")
	m := store.Merchants{Pool: x.migrator}
	l, _ := x.opened()
	if a, _, e := x.card(l, "4111111111111111"); e != nil || a != store.Paid {
		t.Fatal(a, e)
	}
	if e := m.SetProvider(ctx, "leaving", "stopped", 0, "Contract ends"); e == nil {
		t.Fatal("stopped with money that is not settled")
	}
	for _, bad := range []error{m.SetProvider(ctx, "leaving", "gone", 0, "x"), m.SetProvider(ctx, "leaving", "draining", 0, ""), m.SetProvider(ctx, "nobody", "draining", 0, "x"), m.SetProvider(ctx, "leaving", "active", 10, "x")} {
		if bad == nil {
			t.Fatal("accepted")
		}
	}
	if e := m.SetProvider(ctx, "leaving", "draining", 0, "Contract ends"); e != nil {
		t.Fatal(e)
	}
	all, e := m.Providers(ctx)
	if e != nil {
		t.Fatal(e)
	}
	for _, p := range all {
		if p.Code == "leaving" && (p.State != "draining" || p.TakenMinor == "0") {
			t.Fatalf("%+v", p)
		}
	}
	y, _ := setup(t).with("unused")
	if e := (store.Merchants{Pool: y.migrator}).SetProvider(ctx, "unused", "stopped", 0, "Never used"); e != nil {
		t.Fatal(e)
	}
}

func TestProviderRecordsAreOutOfReach(t *testing.T) {
	x := setup(t)
	worker := testdb.Worker(t)
	for _, table := range []string{"providers", "provider_capabilities", "provider_health", "provider_events", "provider_requests", "provider_messages", "provider_credits"} {
		for _, sql := range []string{"select 1 from cufs." + table, "insert into cufs." + table + " default values", "delete from cufs." + table} {
			wantCode(t, x.exec(x.api, sql), denied)
			wantCode(t, x.exec(worker, sql), denied)
		}
	}
	for _, sql := range []string{"select cufs.set_provider('simulator','stopped',null,'x')", "select * from cufs.provider_report()", "select * from cufs.provider_ties('simulator')"} {
		wantCode(t, x.exec(x.api, sql), denied)
		wantCode(t, x.exec(worker, sql), denied)
	}
}
