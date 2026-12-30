package store_test

import (
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// tells delivers a message of the first test bank.
func (x fixture) tells(m provider.Message) (bool, error) {
	x.t.Helper()
	header, body := testdb.Bank("simulator").Tell(m, time.Now())
	return x.f.ReceiveMessage(ctx, "simulator", header, body)
}

// credits tells of money, and lets the API look at what is due.
func (x fixture) credits(m provider.Message) {
	x.t.Helper()
	m.Kind, m.Status = provider.AboutCredit, provider.Succeeded
	if _, e := x.tells(m); e != nil {
		x.t.Fatal(e)
	}
	x.look(m.EventID)
}
func (x fixture) look(event string) {
	x.t.Helper()
	if _, e := x.migrator.Exec(ctx, "update cufs.provider_messages set next_try_at=now()-interval '1 day' where event_id=$1 and state='received'", event); e != nil {
		x.t.Fatal(e)
	}
	if _, e := x.f.ResolveCredits(ctx); e != nil {
		x.t.Fatal(e)
	}
}

// became is the state of a message, with the reason when it was set aside.
func (x fixture) became(event string) (out string) {
	x.t.Helper()
	if e := x.migrator.QueryRow(ctx, "select state||coalesce(' '||why,'') from cufs.provider_messages where event_id=$1", event).Scan(&out); e != nil {
		x.t.Fatal(e)
	}
	return
}
func (x fixture) toAccount() (store.CheckoutLink, store.Session) {
	x.t.Helper()
	l, s := x.opened()
	got, e := x.f.PayByTransfer(ctx, l)
	if e != nil {
		x.t.Fatal(e)
	}
	got.PaymentID = s.PaymentID
	return l, got
}
func (x fixture) view(l store.CheckoutLink) store.Session {
	x.t.Helper()
	s, e := x.f.ViewCheckout(ctx, l)
	if e != nil {
		x.t.Fatal(e)
	}
	return s
}

func TestMoneyThatCameInIsBookedOnce(t *testing.T) {
	x := setup(t)
	bank := testdb.Bank("simulator")
	l, s := x.toAccount()
	// The number of money that came in is also sent by several programs at once.
	first := provider.Message{EventID: testdb.Key(), Kind: provider.AboutCredit, About: bank.CreditReference(s.TransferAccount, 2000, "1"), Status: provider.Succeeded, AmountMinor: 2000, Currency: "NGN"}
	header, body := bank.Tell(first, time.Now())
	news := make([]bool, parallel)
	for _, e := range race(func(i int) (e error) { news[i], e = x.f.ReceiveMessage(ctx, "simulator", header, body); return }) {
		if e != nil {
			t.Fatal(e)
		}
	}
	count := 0
	for _, n := range news {
		if n {
			count++
		}
	}
	if count != 1 {
		t.Fatal("new messages", count)
	}
	for _, e := range race(func(int) error { _, e := x.f.ResolveCredits(ctx); return e }) {
		if e != nil {
			t.Fatal(e)
		}
	}
	x.look(first.EventID)
	if got := x.view(l); got.State != "awaiting_transfer" || got.ReceivedMinor != 2000 || x.became(first.EventID) != "done" {
		t.Fatal(got.State, got.ReceivedMinor, x.became(first.EventID))
	}
	// Another message about the same money books nothing.
	again := first
	again.EventID = testdb.Key()
	x.credits(again)
	if got := x.view(l); got.ReceivedMinor != 2000 || x.became(again.EventID) != "done" {
		t.Fatal(got.ReceivedMinor)
	}
	// The rest pays it, and what is too much goes back.
	x.credits(provider.Message{EventID: testdb.Key(), About: bank.CreditReference(s.TransferAccount, 3500, "2")})
	got := x.view(l)
	if got.State != "paid" || got.ReceivedMinor != 5500 || got.ReturnedMinor != 500 || len(x.booked(s.PaymentID)) != 2 {
		t.Fatal(got.State, got.ReceivedMinor, got.ReturnedMinor, x.booked(s.PaymentID))
	}
	// Money after that goes back whole, and nothing is booked twice.
	x.credits(provider.Message{EventID: testdb.Key(), About: bank.CreditReference(s.TransferAccount, 700, "3")})
	if got = x.view(l); got.ReturnedMinor != 1200 || len(x.booked(s.PaymentID)) != 2 {
		t.Fatal(got.ReturnedMinor)
	}
	// The same number with other words is refused.
	first.AmountMinor = 9
	_, e := x.tells(first)
	wantErr(t, e, store.ErrConflict)
}

func TestMoneyThatFitsNothingIsSetAside(t *testing.T) {
	x := setup(t)
	bank := testdb.Bank("simulator")
	l, s := x.toAccount()
	for why, m := range map[string]provider.Message{
		"unknown_account": {About: bank.CreditReference("9999999999", 5000, testdb.Key())},
		"wrong_amount":    {About: bank.CreditReference(s.TransferAccount, 4000, testdb.Key()), AmountMinor: 5000},
		"wrong_currency":  {About: bank.CreditReference(s.TransferAccount, 5000, testdb.Key()), Currency: "USD"},
	} {
		m.EventID = testdb.Key()
		x.credits(m)
		if got := x.became(m.EventID); got != "set_aside "+why {
			t.Error(why, got)
		}
	}
	// What the bank does not confirm waits an hour, and then a person hears of it.
	m := provider.Message{EventID: testdb.Key(), About: testdb.Bank(provider.Standby).CreditReference(s.TransferAccount, 5000, "1")}
	x.credits(m)
	if got := x.became(m.EventID); got != "received" {
		t.Fatal(got)
	}
	x.f.Now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	x.look(m.EventID)
	x.f.Now = nil
	if got := x.became(m.EventID); got != "set_aside not_confirmed" {
		t.Fatal(got)
	}
	if got := x.view(l); got.ReceivedMinor != 0 || got.State != "awaiting_transfer" {
		t.Fatal(got)
	}
	var told int
	if e := x.migrator.QueryRow(ctx, "select count(*) from cufs.due_alerts(6,interval '1 hour',null)").Scan(&told); e != nil {
		t.Fatal(e)
	}
	if e := x.migrator.QueryRow(ctx, "select count(*) from cufs.alerts a join cufs.provider_messages m on m.id::text=a.subject where a.kind='provider_message' and m.event_id=$1", m.EventID).Scan(&told); e != nil || told != 1 {
		t.Fatal("nobody is told", told, e)
	}
	// What was written down cannot be changed.
	for _, sql := range []string{"update cufs.provider_messages set status='failed' where event_id=$1", "update cufs.provider_messages set state='done',why=null where event_id=$1", "delete from cufs.provider_messages where event_id=$1"} {
		if _, e := x.migrator.Exec(ctx, sql, m.EventID); e == nil {
			t.Error("changed", sql)
		}
	}
}

func TestAMessageMakesUsAskAboutACardPayment(t *testing.T) {
	x := setup(t)
	l, s := x.opened()
	if a, _, e := x.card(l, lateDeclined); e != nil || a != store.Pending {
		t.Fatal(a, e)
	}
	var key string
	if e := x.migrator.QueryRow(ctx, "update cufs.provider_requests set next_ask_at=now()+interval '1 hour' where payment_id=$1 returning key", s.PaymentID).Scan(&key); e != nil {
		t.Fatal(e)
	}
	// It says "succeeded", but that is not what the bank answers when it is asked.
	m := provider.Message{EventID: testdb.Key(), Kind: provider.AboutRequest, About: key, Status: provider.Succeeded}
	if news, e := x.tells(m); e != nil || !news {
		t.Fatal(news, e)
	}
	var id string
	if e := x.migrator.QueryRow(ctx, "select id::text from cufs.provider_messages where event_id=$1", m.EventID).Scan(&id); e != nil {
		t.Fatal(e)
	}
	if _, e := testdb.Worker(t).Exec(ctx, "select * from cufs.handle_message($1)", id); e != nil {
		t.Fatal(e)
	}
	if got := x.became(m.EventID); got != "done" {
		t.Fatal(got)
	}
	if _, e := x.f.ResolveCharges(ctx); e != nil { // due now, not in an hour
		t.Fatal(e)
	}
	if got := x.view(l); got.Pending || got.State != "open" || len(x.booked(s.PaymentID)) != 0 {
		t.Fatal(got)
	}
}
