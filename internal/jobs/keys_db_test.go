package jobs_test

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
	"github.com/riverqueue/river"
)

const (
	firstKey  = "a key that is only for the tests" // testdb.Steps
	secondKey = "another key that is only for the tests"
)

func mainKey(t *testing.T, secret string, others ...string) secondstep.Key {
	t.Helper()
	k, e := secondstep.New(secret, others...)
	if e != nil {
		t.Fatal(e)
	}
	return k
}

// noKeys starts as if no key had ever been written down, before and after, so that other tests keep the one they use.
func (w *world) noKeys() {
	w.t.Helper()
	clear := func() {
		w.exec("alter table cufs.main_keys disable trigger no_delete")
		w.exec("delete from cufs.main_keys")
		w.exec("alter table cufs.main_keys enable trigger no_delete")
	}
	clear()
	w.t.Cleanup(func() {
		w.moveBack()
		clear()
	})
}

// moveBack gives everything in the database back to the key of the other tests, which run after this one.
func (w *world) moveBack() {
	w.t.Helper()
	if _, _, e := store.MoveToKey(w.ctx, w.worker, mainKey(w.t, firstKey, secondKey)); e != nil {
		w.t.Error(e)
	}
	if n := w.leftWith(mainKey(w.t, secondKey).ID()); n != 0 {
		w.t.Errorf("%d things still need the second key", n)
	}
}
func (w *world) leftWith(key string) (n int) {
	w.t.Helper()
	if e := w.admin.QueryRow(w.ctx, "select authenticators+endpoints from cufs.main_key_left($1)", key).Scan(&n); e != nil {
		w.t.Fatal(e)
	}
	return n
}

// use is what the API and the worker do when they start with these keys.
func (w *world) use(k secondstep.Key, refused string) secondstep.Key {
	w.t.Helper()
	out, e := store.KeyInUse(w.ctx, w.worker, k)
	if (refused == "") != (e == nil) || (e != nil && !strings.Contains(e.Error(), refused)) {
		w.t.Fatalf("got %v, want %q", e, refused)
	}
	return out
}
func (w *world) moveKeys(k secondstep.Key) {
	w.t.Helper()
	q, e := jobs.Inserter(w.worker)
	if e == nil {
		x := &jobs.KeyWorker{Pool: w.worker, Steps: k, Queue: q, Log: slog.New(slog.NewTextHandler(w.log, nil))}
		e = x.Work(w.ctx, &river.Job[jobs.MoveKeys]{})
	}
	if e != nil {
		w.t.Fatal(e)
	}
}

// signs sends a test event with the given keys and tells whether every secret signed it.
func (w *world) signs(k secondstep.Key, at string, ep store.Endpoint, secrets ...string) bool {
	w.t.Helper()
	r := newReceiver(w.t)
	id := w.testEvent(ep)
	x := &jobs.WebhookWorker{Pool: w.worker, Steps: k, Client: r.client()}
	if e := x.Work(w.ctx, &river.Job[jobs.WebhookSend]{Args: jobs.WebhookSend{TenantID: w.shop, DeliveryID: id}}); e != nil {
		w.t.Fatal(e)
	}
	got, bodies := r.to(at)
	return len(got) == 1 && !slices.ContainsFunc(secrets, func(s string) bool {
		return !webhook.Verify(bodies[0], got[0].Header.Get("CosmicForge-Signature"), s, time.Now())
	})
}

// confirmed does a second step with a code and tells whether it was right.
func (w *world) confirmed(k secondstep.Key, p person, session, code string) bool {
	w.t.Helper()
	w.exec("update cufs.authenticators set last_step=0 where account_id=$1", p.id)
	a := w.accounts
	a.Steps = k
	s, e := a.BeginConfirm(w.ctx, session)
	if e != nil || s.Method != "app" {
		w.t.Fatal(s, e)
	}
	g, e := a.Try(w.ctx, s.Token)
	if e != nil {
		w.t.Fatal(e)
	}
	_, e = a.Finish(w.ctx, g, code, session, store.Device{Browser: "Chrome"})
	if e != nil && e != store.ErrCodeWrong {
		w.t.Fatal(e)
	}
	return e == nil
}

// A new main key takes over: nobody is locked out, no shop changes its secret, and the old key can go.
func TestChangingTheMainKey(t *testing.T) {
	w := newWorld(t)
	w.noKeys()
	k1, k2 := mainKey(t, firstKey), mainKey(t, secondKey)
	both := mainKey(t, secondKey, firstKey)
	merchants := store.Merchants{Pool: w.admin}

	w.use(both, "start once with only the main key")
	w.use(k1, "")
	w.use(mainKey(t, firstKey, secondKey), "") // the first step: the new key is known but not used yet

	// Made with the first key.
	p := w.member("owner")
	w.exec("update cufs.accounts set password_hash='$argon2id$'||repeat('x',90) where id=$1", p.id)
	session := w.signedIn(p)
	secret, e := w.accounts.StartAuthenticator(w.ctx, session, p.id)
	if e != nil {
		t.Fatal(e)
	}
	app := func() string { return secondstep.Code(secret, secondstep.StepAt(time.Now())) }
	codes, e := w.accounts.ConfirmAuthenticator(w.ctx, session, p.id, app())
	if e != nil || len(codes) != 10 {
		t.Fatal(codes, e)
	}
	at := host()
	ep := w.endpoint("https://"+at+"/cufs", "payment.succeeded")
	before := k1.WebhookSecret(ep.ID, ep.Nonce)
	ep, e = w.finance.RotateEndpointSecret(w.ctx, w.as(p, "owner"), ep.ID, false)
	if e != nil {
		t.Fatal(e)
	}
	now := k1.WebhookSecret(ep.ID, ep.Nonce)
	older := host() // from before keys were written down
	oldEP := w.endpoint("https://"+older+"/cufs", "payment.succeeded")
	w.scopedExec("update cufs.webhook_endpoints set key_id=null where id=$1", oldEP.ID)
	link, _, e := w.finance.CreateCheckout(w.ctx, w.as(p, "owner"), checkout.New{AmountMinor: 5000, ReturnURL: "https://shop.example/done"}, testdb.Key(), k1.CheckoutToken)
	if e != nil || link.KeyID != k1.ID() {
		t.Fatal(link.KeyID, e)
	}

	// The new key without the old one must not start.
	w.use(k2, k1.ID()+" is missing")
	if n := w.count("select count(*) from cufs.main_keys"); n != 1 {
		t.Fatal("a refused key was written down")
	}
	keys := w.use(both, "")
	w.use(k1, k2.ID()+" is missing")

	// Everything made before still works, although nothing has moved yet.
	if !w.confirmed(keys, p, session, app()) || !w.confirmed(keys, p, session, codes[0]) || w.confirmed(keys, p, session, codes[0]) || w.confirmed(keys, p, session, "ABCD-EFGH-IJKL") {
		t.Fatal("codes after the change")
	}
	if !w.signs(keys, at, ep, before, now) || !w.signs(keys, older, oldEP, k1.WebhookSecret(oldEP.ID, oldEP.Nonce)) {
		t.Fatal("webhook secrets changed")
	}
	if token, e := keys.CheckoutTokenOf(link.KeyID, link.ID); e != nil || token != k1.CheckoutToken(link.ID) {
		t.Fatal("the shop gets another link", e)
	}
	accounts := w.accounts
	accounts.Steps = keys
	if s, e := accounts.Security(w.ctx, p.id); e != nil || !s.RenewCodes || s.BackupCodes != 9 {
		t.Fatal(s, e)
	}
	if e := merchants.EndMainKey(w.ctx, k2.ID(), "wrong one", false); e == nil || !strings.Contains(e.Error(), "in use") {
		t.Fatal(e)
	}
	w.exec("update cufs.main_keys set seen_at=now()-interval '3 hours' where id=$1", k1.ID())
	if e := merchants.EndMainKey(w.ctx, k1.ID(), "too early", false); e == nil || !strings.Contains(e.Error(), "not moved yet") {
		t.Fatal(e)
	}

	w.moveKeys(both)
	w.moveKeys(both) // nothing left to do, and nobody is told twice
	// Now the new key alone is enough, and the old one no longer gives a secret away.
	if !w.confirmed(k2, p, session, app()) || !w.signs(k2, at, ep, before, now) || !w.signs(k2, older, oldEP, k1.WebhookSecret(oldEP.ID, oldEP.Nonce)) {
		t.Fatal("moved badly")
	}
	fresh, e := w.finance.Endpoint(w.ctx, w.as(p, "owner"), ep.ID)
	if e != nil || fresh.Nonce == ep.Nonce || k1.WebhookSecret(ep.ID, fresh.Nonce) == now || fresh.RotatingUntil == nil {
		t.Fatal(fresh, e)
	}
	if n := w.count("select count(*) from cufs.account_events where account_id=$1 and action='backup_codes_ending'", p.id); n != 1 {
		t.Fatal(n)
	}
	// A shop that rotates now keeps its old secret for a day, whichever key made it.
	finance := w.finance
	finance.MainKey = k2
	ep, e = finance.RotateEndpointSecret(w.ctx, w.as(p, "owner"), ep.ID, false)
	if e != nil || !w.signs(k2, at, ep, now, k2.WebhookSecret(ep.ID, ep.Nonce)) || w.signs(k2, at, ep, before) {
		t.Fatal("rotating after the change", e)
	}

	// The operator sees what is left. People get two weeks for new backup codes, unless the key leaked.
	list, e := merchants.MainKeys(w.ctx)
	i := slices.IndexFunc(list, func(k store.MainKey) bool { return k.ID == k1.ID() })
	if e != nil || len(list) != 2 || list[i].InUse || list[i].Endpoints != 0 || list[i].WithBackupCodes < 1 || !list[1-i].InUse {
		t.Fatalf("%+v %v", list, e)
	}
	stuck := list[i].Authenticators // left by other tests with keys of their own
	w.exec("delete from cufs.authenticators where coalesce(key_id,cufs.first_key())=$1", k1.ID())
	if e := merchants.EndMainKey(w.ctx, k1.ID(), "replaced", false); e == nil || !strings.Contains(e.Error(), "wait until") {
		t.Fatal(stuck, e)
	}
	if e := merchants.EndMainKey(w.ctx, k1.ID(), "a laptop was stolen", true); e != nil {
		t.Fatal(e)
	}
	if left := w.use(both, ""); len(left.IdentityKeys()) != 1 || len(left.Others()) != 1 {
		t.Fatal("a leaked key is still believed")
	}
	if e := merchants.EndMainKey(w.ctx, k1.ID(), "replaced", false); e != nil {
		t.Fatal(e)
	}
	if s, e := accounts.Security(w.ctx, p.id); e != nil || s.BackupCodes != 0 || s.RenewCodes {
		t.Fatal(s, e)
	}
	if left := w.use(both, ""); len(left.Others()) != 0 {
		t.Fatal("a retired key still counts")
	}
	w.use(k2, "")
	w.use(mainKey(t, firstKey, secondKey), "which was retired")
	if e := merchants.EndMainKey(w.ctx, k1.ID(), "again", false); e == nil {
		t.Fatal("retired twice")
	}
	if _, e := w.admin.Exec(w.ctx, "update cufs.main_keys set retired_at=null,retire_reason=null where id=$1", k1.ID()); e == nil {
		t.Fatal("the record of a retired key changed")
	}

	w.moveBack() // the worker of the tests has only the first key
	w.run()
	m := w.told0(p.email, "Make new backup codes")
	if !strings.HasSuffix(m.Link, "/security") || m.Button != "Open the Security page" || strings.Contains(m.Text+m.Note, "not you") {
		t.Fatalf("%+v", m)
	}
}

func TestAMainKeyThatIsForgotten(t *testing.T) {
	w := newWorld(t)
	w.noKeys()
	k1, k2 := mainKey(t, firstKey), mainKey(t, secondKey)
	w.exec("insert into cufs.main_keys(id,started_at,seen_at) values($1,now()-interval '500 days',now()-interval '20 days'),($2,now()-interval '20 days',now())", k1.ID(), k2.ID())
	w.lookNow(0)
	if got := append(w.alerted(k1.ID()), w.alerted(k2.ID())...); len(got) != 0 {
		t.Fatal(got)
	}
	w.exec("update cufs.main_keys set seen_at=now()-interval '31 days' where id=$1", k1.ID())
	w.lookNow(0)
	if got := w.alerted(k1.ID()); !slices.Equal(got, []string{"key_left"}) {
		t.Fatal(got)
	}
	w.exec("update cufs.main_keys set retired_at=now(),retire_reason='replaced' where id=$1", k1.ID())
	w.exec("insert into cufs.main_keys(id,started_at) values('00000000000000aa',now()-interval '366 days')")
	w.exec("update cufs.main_keys set seen_at=now()+interval '1 minute' where id='00000000000000aa'")
	w.lookNow(0)
	if got := w.alerted("00000000000000aa"); !slices.Equal(got, []string{"key_old"}) {
		t.Fatal(got)
	}
}
