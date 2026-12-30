package jobs_test

import (
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func TestOldCheckoutDetailsAreErased(t *testing.T) {
	w := newWorld(t)
	maker := w.member("maker")
	made := func(state, ago string) string {
		t.Helper()
		s, _, e := w.finance.CreateCheckout(w.ctx, w.as(maker, "maker"), checkout.New{AmountMinor: 5000, Reference: "ORDER-" + testdb.Key(), ReturnURL: "https://shop.example/done", Customer: checkout.Customer{Email: "buyer@example.com"}}, testdb.Key(), testdb.Steps().CheckoutToken)
		if e != nil {
			t.Fatal(e)
		}
		if ago != "" {
			w.scopedExec("alter table cufs.checkout_sessions disable trigger user;update cufs.checkout_sessions set state='" + state + "',closed_at=now()-interval '" + ago + "' where id='" + s.ID + "';alter table cufs.checkout_sessions enable trigger user")
		}
		return s.ID
	}
	old, young, open, held := made("expired", "41 days"), made("cancelled", "39 days"), made("", ""), made("expired", "50 days")
	who := w.member("")
	w.exec("insert into cufs.staff(id,name,role) values($1,'Ada','compliance')", who.id)
	w.scopedExec("insert into cufs.legal_holds(shop_id,payment_id,reason,set_by) select $1::uuid,payment_id,'Case',$3::uuid from cufs.checkout_sessions where tenant_id=$1::uuid and id=$2", w.shop, held, who.id)
	erased := func() (out []string) {
		t.Helper()
		if e := (&jobs.CleanUpWorker{Pool: w.worker}).Work(w.ctx, nil); e != nil {
			t.Fatal(e)
		}
		for _, id := range []string{old, young, open, held} {
			if s, e := w.finance.CheckoutSession(w.ctx, w.as(maker, "maker"), id); e != nil {
				t.Fatal(e)
			} else if s.CustomerEmail == "" {
				out = append(out, id)
			}
		}
		return
	}
	if got := erased(); len(got) != 0 { // nobody decided yet, so nothing goes by itself
		t.Fatal(got)
	}
	m := store.Merchants{Pool: w.admin}
	days := func(n int) *int { return &n }
	if m.SetRetention(w.ctx, "checkout_details", days(29), "x") == nil || m.SetRetention(w.ctx, "payments", days(40), "x") == nil || m.SetRetention(w.ctx, "checkout_details", days(40), "") == nil {
		t.Fatal("a wrong rule was taken")
	}
	t.Cleanup(func() {
		if e := m.SetRetention(w.ctx, "checkout_details", nil, "Test over"); e != nil {
			t.Error(e)
		}
	})
	if e := m.SetRetention(w.ctx, "checkout_details", days(40), "Test"); e != nil {
		t.Fatal(e)
	}
	for range 2 { // the second time there is nothing left to do
		if got := erased(); len(got) != 1 || got[0] != old {
			t.Fatal(got, old)
		}
	}
	if n := w.count("select count(*) from cufs.privacy_requests where kind='retention' and details->'erased'->>'checkouts'='1'"); n != 1 {
		t.Fatal(n)
	}
	if rules, e := m.Retention(w.ctx); e != nil || len(rules) != 2 || rules[0].What != "checkout_details" || *rules[0].Days != 40 || rules[1].Days != nil {
		t.Fatal(rules, e)
	}
}
