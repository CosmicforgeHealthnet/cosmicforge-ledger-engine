package jobs_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// signedIn gives a person a session with a second step a moment ago.
func (w *world) signedIn(p person) string {
	w.t.Helper()
	token := store.NewSecret()
	w.exec("insert into cufs.sessions(token_hash,account_id,expires_at,verified_at) values($1,$2,now()+interval '1 hour',now())", store.Digest(token), p.id)
	return token
}
func (w *world) told0(email, subject string) (out mail.Message) {
	w.t.Helper()
	w.wait(subject, func() bool {
		all := w.mail.to(email)
		i := slices.IndexFunc(all, func(m mail.Message) bool { return m.Subject == subject })
		if i >= 0 {
			out = all[i]
		}
		return i >= 0
	})
	return
}

func TestEmailsAboutTheAccountItself(t *testing.T) {
	w := newWorld(t)
	ada, obi := w.member("owner"), w.member("owner")
	session := w.signedIn(ada)
	w.run()

	if e := w.accounts.ChangeEmail(w.ctx, session, obi.email); e != nil {
		t.Fatal(e)
	}
	if m := w.told0(obi.email, "This email already has an account"); strings.Contains(m.Link+m.Text, "code") || strings.Contains(m.Text, ada.email) {
		t.Fatal(m)
	}
	to := strings.ToLower(testdb.Key()) + "@example.test"
	if e := w.accounts.ChangeEmail(w.ctx, session, to); e != nil {
		t.Fatal(e)
	}
	_, code, ok := strings.Cut(w.told0(to, "Confirm your new email").Link, web+"/confirm-email#code=")
	if !ok {
		t.Fatal("no code in the link")
	}
	if got, e := w.accounts.ConfirmEmail(w.ctx, session, code); e != nil || got != to {
		t.Fatal(got, e)
	}
	w.told0(ada.email, "Your account uses another email now")
	w.told0(to, "Your email address was changed")
	if _, e := w.accounts.MyData(w.ctx, session); e != nil {
		t.Fatal(e)
	}
	w.told0(to, "A copy of your data was made")

	if e := w.accounts.CloseAccount(w.ctx, session, to); e != nil {
		t.Fatal(e)
	}
	if m := w.told0(to, "Your account is closed"); m.Link != "" {
		t.Fatal(m)
	}
	if m := w.told0(obi.email, "Someone left your shop"); !strings.Contains(m.Text, to+" closed their account and left") || strings.Contains(m.Text, "closed.invalid") {
		t.Fatal(m)
	}
}

func TestWhoItWasIsForgottenLater(t *testing.T) {
	w := newWorld(t)
	w.member("owner")
	clerk, customer := w.member("maker"), w.member("")
	for _, p := range []person{clerk, customer} {
		if e := w.accounts.CloseAccount(w.ctx, w.signedIn(p), p.email); e != nil {
			t.Fatal(e)
		}
	}
	kept := func(p person) int {
		return w.count("select count(*) from cufs.closed_accounts where email=$1", p.email)
	}
	if kept(clerk) != 1 || kept(customer) != 0 { // somebody without a shop approved nothing
		t.Fatal(kept(clerk), kept(customer))
	}
	clean := func() {
		t.Helper()
		if e := (&jobs.CleanUpWorker{Pool: w.worker}).Work(w.ctx, nil); e != nil {
			t.Fatal(e)
		}
	}
	w.exec("update cufs.closed_accounts set closed_at=now()-interval '400 days' where account_id=$1", clerk.id)
	w.exec("update cufs.account_mails set created_at=now()-interval '3 days' where account_id=$1", clerk.id)
	clean()
	if n := w.count("select count(*) from cufs.account_mails where account_id=$1", clerk.id); kept(clerk) != 1 || n != 0 {
		t.Fatal("nobody decided yet, but the emails go", kept(clerk), n)
	}
	m, days := store.Merchants{Pool: w.admin}, 365
	t.Cleanup(func() {
		if e := m.SetRetention(w.ctx, "closed_accounts", nil, "Test over"); e != nil {
			t.Error(e)
		}
	})
	if e := m.SetRetention(w.ctx, "closed_accounts", &days, "Test"); e != nil {
		t.Fatal(e)
	}
	w.exec("insert into cufs.staff(id,name,role) values($1,'Ada','compliance')", w.member("").id)
	w.exec("insert into cufs.legal_holds(shop_id,reason,set_by) select $1,'Case',id from cufs.staff order by created_at desc limit 1", w.shop)
	clean()
	if kept(clerk) != 1 {
		t.Fatal("a legal hold on the shop")
	}
	w.exec("alter table cufs.legal_holds disable trigger user")
	w.exec("delete from cufs.legal_holds where shop_id=$1", w.shop)
	w.exec("alter table cufs.legal_holds enable trigger user")
	clean()
	if kept(clerk) != 0 {
		t.Fatal("still there")
	}
}

func TestAProofThatEndsIsNoticed(t *testing.T) {
	w := newWorld(t)
	w.told("2 days")
	a, b := w.member(""), w.member("")
	w.exec("insert into cufs.staff(id,name,role) values($1,'Ada','compliance'),($2,'Obi','compliance')", a.id, b.id)
	add := func(kind string, left int, confirmed bool) (id string) {
		t.Helper()
		if e := w.admin.QueryRow(w.ctx, `insert into cufs.proofs(shop_id,kind,source,source_ref,issued_on,ends_on,recorded_by,confirmed_by,confirmed_at)
 select $1,$2,'Register','1',current_date-100,(now() at time zone 'Africa/Lagos')::date+$3::integer,$4,case when $6 then $5::uuid end,case when $6 then now() end returning id::text`, w.shop, kind, left, a.id, b.id, confirmed).Scan(&id); e != nil {
			t.Fatal(e)
		}
		return
	}
	soon, just, far, waiting, replaced := add("company", 14, true), add("licence", -14, true), add("owners", 15, true), add("bank_account", 3, false), add("address", 3, true)
	add("address", 300, false)
	w.lookNow(0)
	for id, want := range map[string]bool{soon: true, just: true, far: false, waiting: false, replaced: false} {
		if got := slices.Contains(w.alerted(id), "proof_ending"); got != want {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
}
