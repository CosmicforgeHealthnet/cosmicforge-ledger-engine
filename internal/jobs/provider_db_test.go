package jobs_test

import (
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// two are providers of these tests only, so nothing here touches the ones that the other tests use.
type two struct {
	*world
	a, b *bank
	bank provider.Router
}

func (o *two) sql(q string, args ...any) {
	o.t.Helper()
	if _, e := o.admin.Exec(o.ctx, q, args...); e != nil {
		o.t.Fatal(e)
	}
}
func by(code string, o provider.Outcome) func() (provider.Evidence, error) {
	return func() (provider.Evidence, error) {
		return provider.Evidence{Provider: code, Reference: "ref-" + code, Outcome: o, Reason: map[bool]string{true: "Refused"}[o == provider.Failed]}, nil
	}
}
func newTwo(t *testing.T) *two {
	t.Helper()
	o := &two{world: newWorld(t), a: &bank{execute: by("test_a", provider.Succeeded), verify: by("test_a", provider.Succeeded)}, b: &bank{execute: by("test_b", provider.Succeeded), verify: by("test_b", provider.Succeeded)}}
	o.bank = provider.Router{Providers: []provider.Provider{{Code: "test_a", Out: o.a}, {Code: "test_b", Out: o.b}}, Book: store.Routes{Pool: testdb.Worker(t)}}
	o.sql("insert into cufs.providers(code,name,rank) values('test_a','Test A',900),('test_b','Test B',901) on conflict do nothing")
	o.sql("insert into cufs.provider_capabilities(provider,capability,currency) select p,c,'NGN' from unnest(array['test_a','test_b']) p,unnest(array['refund','transfer','settlement','return']) c on conflict do nothing")
	o.sql("update cufs.providers set state='active' where code like 'test%'")
	o.sql("delete from cufs.provider_health where provider like 'test%'")
	return o
}
func (o *two) set(code, state string) {
	o.sql("update cufs.providers set state=$2 where code=$1", code, state)
}

// aged makes the last send of a request look eleven minutes old.
func (o *two) aged(id string) {
	o.sql("update cufs.provider_requests set sent_at=now()-interval '11 minutes' where key=$1 and state='open'", id)
}
func (o *two) goes(id string, waiting bool) {
	o.t.Helper()
	if e := o.try(o.bank, id); waits(e) != waiting || (!waiting && e != nil) {
		o.t.Fatal(e)
	}
}
func (o *two) sent(a, b int) {
	o.t.Helper()
	if o.a.executes != a || o.b.executes != b {
		o.t.Fatalf("a was sent %d and b %d, want %d and %d", o.a.executes, o.b.executes, a, b)
	}
}

// done checks that the money left once, and who has the evidence.
func (o *two) done(id, by string) {
	o.t.Helper()
	if s := o.state(id).State; s != "succeeded" {
		o.t.Fatal(s)
	}
	var entries int
	var who string
	if e := store.Scoped(o.ctx, o.admin, o.shop, func(tx pgx.Tx) error {
		return tx.QueryRow(o.ctx, "select (select count(*) from cufs.journal where intent_id=$1),provider from cufs.executions where intent_id=$1", id).Scan(&entries, &who)
	}); e != nil || entries != 1 || who != by {
		o.t.Fatal(entries, who, e)
	}
}

func TestAnUnclearRequestNeverMoves(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.a.execute, o.a.verify = silent, silent
	o.goes(i.ID, true)
	// Not after a long time, and not when the provider is going away.
	o.set("test_a", "draining")
	for range 3 {
		o.aged(i.ID)
		o.goes(i.ID, true)
	}
	o.sent(1, 0)
	o.a.verify = by("test_a", provider.Succeeded) // a late success
	o.goes(i.ID, false)
	o.sent(1, 0)
	o.done(i.ID, "test_a")
}

func TestARequestThatNeverCameMovesOnce(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.a.execute, o.a.verify = silent, by("test_a", provider.NotFound)
	o.goes(i.ID, true)
	o.set("test_a", "draining")
	o.goes(i.ID, true) // it was sent a moment ago, so it may still be on its way
	o.sent(1, 0)
	o.aged(i.ID)
	o.b.execute = silent
	o.goes(i.ID, true)
	o.sent(1, 1)
	o.goes(i.ID, false) // from now on only the second one is asked
	o.sent(1, 1)
	if o.b.verifies != 1 {
		t.Fatal(o.b.verifies)
	}
	o.done(i.ID, "test_b")
	// The first provider cannot answer for it any more, whoever asks.
	if e := (store.Routes{Pool: testdb.Worker(t)}).Note(o.ctx, provider.Request{ShopID: o.shop, IdempotencyKey: i.ID}, "test_a", false, false, provider.Evidence{Provider: "test_a", Reference: "x", Outcome: provider.Succeeded}); e == nil {
		t.Fatal("the first provider was believed")
	}
}

// While the provider is well, what it never received goes to it again.
func TestTheSameProviderGetsItAgain(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.a.execute, o.a.verify = silent, by("test_a", provider.NotFound)
	o.goes(i.ID, true)
	o.a.execute = by("test_a", provider.Succeeded)
	o.goes(i.ID, false)
	o.sent(2, 0)
	o.done(i.ID, "test_a")
}

func TestAProviderWithProblemsRests(t *testing.T) {
	o := newTwo(t)
	o.a.execute, o.a.verify = silent, silent
	for range 5 {
		o.goes(o.approved().ID, true)
	}
	o.sent(5, 0)
	next := o.approved()
	o.goes(next.ID, false)
	o.sent(5, 1)
	o.done(next.ID, "test_b")
	// After its rest it gets one request. While that has no answer, everything else still goes to the other one.
	o.sql("update cufs.provider_health set rests_until=now()-interval '1 second' where provider='test_a'")
	o.goes(o.approved().ID, true)
	o.goes(o.approved().ID, false)
	o.sent(6, 2)
	o.sql("update cufs.provider_health set rests_until=now()-interval '1 second' where provider='test_a'")
	o.a.execute = by("test_a", provider.Succeeded)
	for range 2 {
		o.goes(o.approved().ID, false)
	}
	o.sent(8, 2)
}

func TestNobodyToSendItTo(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.set("test_a", "stopped")
	o.set("test_b", "draining")
	for range 2 {
		o.goes(i.ID, true)
	}
	if o.state(i.ID).State != "processing" { // the money stays held
		t.Fatal(o.state(i.ID))
	}
	o.sent(0, 0)
	o.set("test_b", "active")
	o.goes(i.ID, false)
	o.sent(0, 1)
	o.done(i.ID, "test_b")
}

// The shop sees the same payment, refund and books, whoever carries them out.
func TestReplacingAProviderChangesNothingForTheShop(t *testing.T) {
	o := newTwo(t)
	first := o.approved()
	o.goes(first.ID, false)
	before, _ := o.finance.Balance(o.ctx, o.as(person{id: "reader"}, "owner"))
	o.set("test_a", "draining")
	if again, _ := o.finance.Balance(o.ctx, o.as(person{id: "reader"}, "owner")); again.PayableMinor != before.PayableMinor || again.Available != before.Available || again.Held != before.Held {
		t.Fatal(before, again)
	}
	second := o.approved()
	o.goes(second.ID, false)
	o.sent(1, 1)
	o.done(first.ID, "test_a")
	o.done(second.ID, "test_b")
	a, b := o.state(first.ID), o.state(second.ID)
	a.ID, a.Reference, a.PaymentID, a.CreatedBy, a.CreatedAt, a.UpdatedAt, a.ExpiresAt = b.ID, b.Reference, b.PaymentID, b.CreatedBy, b.CreatedAt, b.UpdatedAt, b.ExpiresAt
	if a != b {
		t.Fatalf("%+v\n%+v", a, b)
	}
}

// An older release, or a mistake, asks the wrong provider: the database does not book its answer.
func TestTheWrongProviderIsNotBelieved(t *testing.T) {
	o := newTwo(t)
	i := o.approved()
	o.a.execute, o.a.verify = silent, silent
	o.goes(i.ID, true)
	if e := testdb.Executions(t).Finish(o.ctx, o.shop, i.ID, provider.Evidence{Provider: "test_b", Reference: "x", Outcome: provider.Succeeded}); e == nil {
		t.Fatal("booked")
	}
	o.a.verify = by("test_b", provider.Succeeded) // an answer in somebody else's name
	o.goes(i.ID, true)
	if o.state(i.ID).State != "processing" {
		t.Fatal(o.state(i.ID).State)
	}
}

// Nobody can write down a second provider for one request, also not many at the same moment.
func TestOneProviderForEachRequest(t *testing.T) {
	o := newTwo(t)
	r := provider.Request{ShopID: o.shop, IntentID: "x", IdempotencyKey: testdb.Key(), Capability: "transfer", Currency: "NGN", AmountMinor: 5}
	book := store.Routes{Pool: testdb.Worker(t)}
	won := make(chan bool, 10)
	for range 10 {
		go func() {
			code, e := book.Take(o.ctx, r, []string{"test_a", "test_b"})
			won <- e == nil && code != ""
		}()
	}
	n := 0
	for range 10 {
		if <-won {
			n++
		}
	}
	if n != 1 {
		t.Fatal(n)
	}
	r.AmountMinor = 6 // the same key for something else
	if _, e := book.Holder(o.ctx, r); e != nil {
		t.Fatal(e)
	}
	if _, e := book.Take(o.ctx, r, []string{"test_a"}); e == nil {
		t.Fatal("another request with the same key")
	}
}
