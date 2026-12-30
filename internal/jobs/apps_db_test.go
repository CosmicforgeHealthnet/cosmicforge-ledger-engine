package jobs_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// Events arrive late, twice and in the wrong order. The newest version stays, and nothing else follows from any of them.
func TestLateEventsDoNotUndoNewerOnes(t *testing.T) {
	w := newWorld(t)
	owner := w.member("owner")
	application, e := w.finance.RegistryCreate(w.ctx, w.as(owner, "owner"), "applications", "Bookings")
	if e != nil {
		t.Fatal(e)
	}
	m, code := store.Merchants{Pool: w.admin}, "jobs-"+time.Now().Format("150405000000")
	public, _, _ := ed25519.GenerateKey(nil)
	if e = m.SetApp(w.ctx, store.ConnectedApp{Code: code, Name: "HealthNet", Merchant: w.shop, Application: application.ID, Scopes: []string{"events", "payments"}, EventKey: base64.StdEncoding.EncodeToString(public)}); e != nil {
		t.Fatal(e)
	}
	app := identity.Principal{Issuer: identity.AppIssuer, Role: identity.KeyRole, TenantID: w.shop, ApplicationID: application.ID, Scopes: "events payments read"}
	if e = w.admin.QueryRow(w.ctx, "select id::text from cufs.connected_apps where code=$1", code).Scan(&app.Subject); e != nil {
		t.Fatal(e)
	}
	pay := func() string {
		out, _, e := w.finance.Create(w.ctx, app, financial.CreateIntent{Kind: "payment", AmountMinor: 2500, Currency: "NGN", Reference: testdb.Key(), ApplicationID: application.ID}, testdb.Key())
		if e != nil {
			t.Fatal(e)
		}
		return out.ID
	}
	first, second := pay(), pay()
	w.run()
	report := func(typ string, version int, payment *string, want string) {
		t.Helper()
		in := financial.AppEvent{Type: typ, SchemaVersion: 1, OccurredAt: time.Now(), Producer: code, Tenant: w.shop, Jurisdiction: "NG", Intent: payment, EntityVersion: version}
		in.Payload.Reference = "APT-1"
		if e := w.admin.QueryRow(w.ctx, "select gen_random_uuid()::text").Scan(&in.ID); e != nil {
			t.Fatal(e)
		}
		got, _, e := w.finance.ReceiveAppEvent(w.ctx, app, in, []byte(in.ID), "signed")
		if e != nil {
			t.Fatal(e)
		}
		for range 200 {
			var state string
			if e = store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
				return tx.QueryRow(w.ctx, "select state from cufs.app_events where id=$1", got.ID).Scan(&state)
			}); e != nil {
				t.Fatal(e)
			}
			if state == want {
				return
			}
			if state != "received" {
				t.Fatalf("%s version %d is %s, want %s", typ, version, state, want)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("the worker did not handle the event")
	}
	report("appointment.completed", 3, &first, "applied")
	report("appointment.cancelled", 2, &first, "outdated")
	report("appointment.completed", 3, nil, "outdated")
	report("appointment.missed", 3, nil, "conflict")
	report("appointment.completed", 4, &second, "conflict")
	report("order.cancelled", 1, nil, "applied") // another thing with the same number
	outcome := func(want string, version int) {
		t.Helper()
		out, total, e := w.finance.AppOutcomes(w.ctx, app, store.AppFilter{Payment: first, Limit: 10})
		if e != nil || total != 1 || out[0].Outcome != want || out[0].EntityVersion != version {
			t.Fatal(out, total, e)
		}
	}
	outcome("done", 3)
	report("appointment.cancelled", 5, nil, "applied") // keeps its payment
	outcome("cancelled", 5)
	got, e := w.finance.Get(w.ctx, app, first)
	if e != nil || got.State != "created" {
		t.Fatal("an event changed the payment", got.State, e)
	}
	for _, q := range []string{"update cufs.app_events set body='x' where tenant_id=$1", "delete from cufs.app_events where tenant_id=$1", "update cufs.app_events set state='applied' where tenant_id=$1 and state='outdated'"} {
		if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error { _, e := tx.Exec(w.ctx, q, w.shop); return e }); testdb.Code(e) != "P0001" {
			t.Error(q, e)
		}
	}
}
