package store_test

import (
	"errors"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func (x fixture) sent() {
	x.t.Helper()
	if e := x.exec(x.migrator, "update cufs.checkout_sessions set receipt_state='sent' where receipt_state='queued'"); e != nil {
		x.t.Fatal(e)
	}
}

// Even the owner of the tables cannot change what somebody agreed to, bring back what was erased, or erase more than details.
func TestPrivacyRecordsAreGuarded(t *testing.T) {
	x := setup(t)
	c := x.savedCard()
	refused := func(sql string) {
		t.Helper()
		if e := x.exec(x.migrator, sql); testdb.Code(e) != raised && testdb.Code(e) != "23514" {
			t.Errorf("%s: %v", sql, e)
		}
	}
	for _, sql := range []string{"update cufs.consents set ends_at=ends_at+interval '1 day'", "update cufs.consents set withdrawn_at=now()-interval '1 day',withdrawn_by='x'", "delete from cufs.consents",
		"update cufs.customers set created_at=now()", "delete from cufs.customers", "update cufs.customers set erased_at=now()", "update cufs.checkout_sessions set description='x'", "update cufs.checkout_sessions set erased_at=now()",
		"update cufs.checkout_sessions set customer_email=null", "update cufs.checkout_sessions set receipt_state='none',customer_email=null,erased_at=now(),return_url=cufs.site_of(return_url),failures=failures+1"} {
		refused(sql)
	}
	x.sent()
	if _, e := x.f.EraseCustomer(ctx, x.As("owner"), c.CustomerID, "Asked"); e != nil {
		t.Fatal(e)
	}
	for _, sql := range []string{"update cufs.customers set reference='back'", "update cufs.checkout_sessions set erased_at=null", "update cufs.checkout_sessions set customer_email='a@example.com'", "update cufs.checkout_sessions set erased_at=now()+interval '1 day'",
		"update cufs.privacy_requests set reason='x'", "delete from cufs.privacy_requests", "update cufs.consents set withdrawn_at=null,withdrawn_by=null"} {
		refused(sql)
	}
	// The API and the worker reach the details only through the functions.
	worker := testdb.Worker(t)
	for _, sql := range []string{"update cufs.customers set email='a@example.com'", "update cufs.checkout_sessions set erased_at=now()", "update cufs.webhook_deliveries set payload='{}'", "select 1 from cufs.legal_holds", "insert into cufs.legal_holds default values",
		"select 1 from cufs.retention_rules", "update cufs.retention_rules set days=30", "select cufs.wipe_checkouts(gen_random_uuid(),'{}')", "select cufs.is_held(gen_random_uuid(),null,null)", "select cufs.live_customer(gen_random_uuid(),gen_random_uuid())"} {
		wantCode(t, x.exec(x.api, sql), denied)
		wantCode(t, x.exec(worker, sql), denied)
	}
	wantCode(t, x.exec(x.api, "select cufs.forget_old(1)"), denied)
	wantCode(t, x.exec(worker, "select * from cufs.erase_customer(gen_random_uuid(),gen_random_uuid(),'x','x')"), denied)
}

func TestErasingWhileThingsHappen(t *testing.T) {
	x := setup(t)
	c := x.savedCard()
	x.sent()
	// Charges and erasures at the same moment: one erasure, and no charge after it.
	errs := race(func(i int) error {
		if i%2 == 0 {
			_, e := x.f.EraseCustomer(ctx, x.As("owner"), c.CustomerID, "Asked")
			return e
		}
		_, _, e := x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, store.Charge{AmountMinor: 100, Currency: "NGN"}, testdb.Key())
		return e
	})
	erased := 0
	for i, e := range errs {
		switch {
		case i%2 == 0 && e == nil:
			erased++
		case i%2 == 0 && errors.Is(e, store.ErrNotFound), i%2 == 1 && (e == nil || errors.Is(e, store.ErrCardRemoved)):
		default:
			t.Error(i, e)
		}
	}
	if erased != 1 {
		t.Fatal("erased", erased)
	}
	_, _, e := x.f.ChargeSavedCard(ctx, x.As("maker"), c.ID, store.Charge{AmountMinor: 100, Currency: "NGN"}, testdb.Key())
	wantErr(t, e, store.ErrCardRemoved)
	if e := x.exec(x.migrator, `insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,customer_id) values($1,'sandbox','payment',100,'NGN',$2,'created','test',$3)`, x.ID, testdb.Key(), c.CustomerID); testdb.Code(e) != "23503" {
		t.Fatal(e)
	}
}

// A consent that is over stops a charge in the database too, whatever asks for it.
func TestAChargeNeedsAConsentThatHolds(t *testing.T) {
	x := setup(t)
	c := x.savedCard()
	charge := `insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,channel,customer_id,card_id) values($1,'sandbox','payment',100,'NGN',$2,'created','test','card',$3,$4)`
	if e := x.exec(x.migrator, charge, x.ID, testdb.Key(), c.CustomerID, c.ID); e != nil {
		t.Fatal(e)
	}
	e := store.Scoped(ctx, x.migrator, x.ID, func(tx pgx.Tx) error {
		for _, sql := range []string{"alter table cufs.consents disable trigger user", "update cufs.consents set ends_at=now()-interval '1 second'", "alter table cufs.consents enable trigger user"} {
			if _, e := tx.Exec(ctx, sql); e != nil {
				return e
			}
		}
		_, e := tx.Exec(ctx, charge, x.ID, testdb.Key(), c.CustomerID, c.ID)
		return e
	})
	wantCode(t, e, raised)
}
