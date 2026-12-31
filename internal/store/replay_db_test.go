package store_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// Many changes of one record at once still give the numbers 1, 2, 3 …, and a higher one is also later. A number that somebody writes is ignored.
func TestEventNumbersHaveNoGapsAndNoTwins(t *testing.T) {
	x := setup(t)
	record := x.create("payment").ID
	var all sync.WaitGroup
	for range 12 {
		all.Go(func() {
			for range 5 {
				if e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
					_, e := tx.Exec(ctx, "insert into cufs.outbox(tenant_id,mode,event_type,aggregate_id,version,sequence) values($1,'sandbox','test.event',$2,1,7)", x.ID, record)
					return e
				}); e != nil {
					t.Error(e)
				}
			}
		})
	}
	all.Wait()
	got, e := store.Merchants{Pool: x.migrator}.Events(ctx, x.ID, record)
	if e != nil || len(got) != 61 {
		t.Fatal(len(got), e)
	}
	for n, ev := range got {
		if ev.Sequence != int64(n+1) {
			t.Fatal(n, ev)
		}
	}
	if other, e := (store.Merchants{Pool: x.migrator}).Events(ctx, x.ID, x.create("payment").ID); e != nil || other[0].Sequence != 1 {
		t.Fatal("each record counts for itself", other, e)
	}
}

// forgets is a bank that finds nothing.
type forgets struct{}

func (forgets) Credit(context.Context, string) (provider.Credit, bool, error) {
	return provider.Credit{}, false, nil
}

// Money that was set aside is booked after another look, once, and only when the bank confirms it.
func TestMoneyThatWasSetAsideIsLookedForAgain(t *testing.T) {
	x := setup(t)
	l, s := x.toAccount()
	bank, m := testdb.Bank("simulator"), store.Merchants{Pool: x.migrator}
	msg := provider.Message{EventID: testdb.Key(), Kind: provider.AboutCredit, Status: provider.Succeeded, About: bank.CreditReference(s.TransferAccount, 5000, testdb.Key())}
	id := func() (out string) {
		if e := x.migrator.QueryRow(ctx, "select id::text from cufs.provider_messages where event_id=$1", msg.EventID).Scan(&out); e != nil {
			t.Fatal(e)
		}
		return
	}
	// For over an hour the bank did not find its own money.
	providers := x.f.Providers
	x.f.Providers = slices.Clone(providers)
	for i := range x.f.Providers {
		x.f.Providers[i].Credits = forgets{}
	}
	if _, e := x.tells(msg); e != nil {
		t.Fatal(e)
	}
	x.f.Now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	x.look(msg.EventID)
	x.f.Now, x.f.Providers = nil, providers
	if got := x.became(msg.EventID); got != "set_aside not_confirmed" {
		t.Fatal(got)
	}
	if e := m.RetryMessage(ctx, nil, id(), "The bank is back"); e != nil {
		t.Fatal(e)
	}
	x.look(msg.EventID)
	if got := x.view(l); x.became(msg.EventID) != "done" || got.ReceivedMinor != 5000 {
		t.Fatal(x.became(msg.EventID), got.ReceivedMinor)
	}
	if e := m.RetryMessage(ctx, nil, id(), "Again"); e == nil {
		t.Fatal("opened twice")
	}
}
