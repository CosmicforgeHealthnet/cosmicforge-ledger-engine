package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func payoutBody(recipient string, amount int64) string {
	return fmt.Sprintf(`{"amount_minor":%d,"currency":"NGN","recipient_id":"%s","reference":"%s","reason":"Weekly earnings"}`, amount, recipient, testdb.Key())
}

// newPayout is a payout of ₦25.00 to a new recipient, with money to pay it.
func (c client) newPayout() string {
	c.t.Helper()
	testdb.Fund(c.t, testdb.Migrator(c.t), c.ID, 1_000_000)
	return payoutBody(c.recipient(), 2500)
}

// payoutID asks for a payout of ₦25.00 to a new recipient, with money to pay it.
func (c client) payoutID() string {
	c.t.Helper()
	testdb.Fund(c.t, testdb.Migrator(c.t), c.ID, 1_000_000)
	r := c.do("maker", "POST", "/payouts", payoutBody(c.recipient(), 2500))
	c.want(r, 201, "")
	return r.Body["id"].(string)
}

// hook gives the webhook that an event of the record would send: its type and data.
func (c client) hook(record, event string) (string, map[string]any) {
	c.t.Helper()
	var typ string
	var data []byte
	e := store.Scoped(context.Background(), testdb.Migrator(c.t), c.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `select w.event_type,w.data::text from cufs.outbox o cross join lateral cufs.webhook_event(o.tenant_id,o.id) w
   where o.tenant_id=$1 and o.aggregate_id=$2 and o.event_type=$3`, c.ID, record, event).Scan(&typ, &data)
	})
	if e != nil {
		c.t.Fatal(e)
	}
	out := map[string]any{}
	if e = json.Unmarshal(data, &out); e != nil {
		c.t.Fatal(e)
	}
	return typ, out
}

func TestPayoutsFromAShopServer(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 10000)
	secret, _ := c.newKey(c.app("Marketplace"), "secret", "Server")
	made := c.with(secret, "POST", "/recipients", `{"bank_code":"900001","account_number":"0123454821","reference":"seller:42"}`)
	c.want(made, 201, "")
	recipient := made.Body["id"].(string)

	in, key := payoutBody(recipient, 4000), testdb.Key()
	first := c.with(secret, "POST", "/payouts", in, "Idempotency-Key", key)
	c.want(first, 201, "")
	p := first.Body
	to := p["recipient"].(map[string]any)
	if p["kind"] != "transfer" || p["state"] != "approval_pending" || p["amount_minor"] != float64(4000) || p["reason"] != "Weekly earnings" ||
		to["id"] != recipient || to["reference"] != "seller:42" || to["last4"] != "4821" || to["bank"] != "CosmicForge Test Bank" || to["state"] != "active" {
		t.Fatal(p)
	}
	id := p["id"].(string)
	// The same request again is the same payout; another request with the key is refused.
	again := c.with(secret, "POST", "/payouts", in, "Idempotency-Key", key)
	c.want(again, 200, "")
	if again.Body["id"] != id || again.Header.Get("Idempotent-Replay") != "true" {
		t.Fatal(again.Body)
	}
	c.want(c.with(secret, "POST", "/payouts", payoutBody(recipient, 4001), "Idempotency-Key", key), 409, "conflict")
	// The waiting payout holds its money, so a second one cannot take more than is left.
	c.want(c.with(secret, "POST", "/payouts", payoutBody(recipient, 6001)), 409, "not_enough_available")
	// A server still may not ask for a transfer that goes to nobody.
	c.want(c.with(secret, "POST", "/intents", body("transfer")), 403, "forbidden")
	c.want(c.with(secret, "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 403, "forbidden")

	c.want(c.with(secret, "GET", "/payouts/"+id, ""), 200, "")
	c.want(c.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"Earnings checked"}`), 200, "")
	done := c.with(secret, "GET", "/payouts/"+id, "")
	if done.Body["state"] != "approved" || done.Body["decision_reason"] != "Earnings checked" {
		t.Fatal(done.Body)
	}
	testdb.Execute(t, c.ID, id)
	if sent := c.with(secret, "GET", "/payouts/"+id, ""); sent.Body["state"] != "succeeded" {
		t.Fatal(sent.Body)
	}
	typ, data := c.hook(id, "intent.succeeded")
	if typ != "payout.succeeded" || data["object"] != "payout" || data["status"] != "succeeded" || data["amount_minor"] != float64(4000) ||
		data["recipient"].(map[string]any)["reference"] != "seller:42" || data["recipient"].(map[string]any)["account_name"] == "" {
		t.Fatal(typ, data)
	}
	if b := c.do("owner", "GET", "/balances", ""); b.Body["available_minor"] != "6000" {
		t.Fatal("a payout leaves the balance", b.Body)
	}
}

func TestPayoutChecks(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 10000)
	recipient := c.recipient()
	for _, x := range []struct{ name, body, code, problem string }{
		{"no recipient", `{"amount_minor":100,"currency":"NGN"}`, "422", "invalid_payout"},
		{"bad recipient id", `{"amount_minor":100,"currency":"NGN","recipient_id":"x"}`, "422", "invalid_payout"},
		{"zero", payoutBody(recipient, 0), "422", "invalid_payout"},
		{"dollars", `{"amount_minor":100,"currency":"USD","recipient_id":"` + recipient + `"}`, "422", "invalid_payout"},
		{"long reason", `{"amount_minor":100,"currency":"NGN","recipient_id":"` + recipient + `","reason":" x"}`, "422", "invalid_payout"},
		{"unknown field", `{"amount_minor":100,"currency":"NGN","recipient_id":"` + recipient + `","kind":"payment"}`, "400", "invalid_json"},
		{"unknown recipient", payoutBody("00000000-0000-4000-8000-000000000000", 100), "404", "recipient_not_found"},
		{"too much", payoutBody(recipient, 10001), "409", "not_enough_available"},
	} {
		if r := c.do("maker", "POST", "/payouts", x.body); fmt.Sprint(r.Code) != x.code || r.Body["code"] != x.problem {
			t.Errorf("%s: %d %v", x.name, r.Code, r.Body)
		}
	}
	c.want(c.do("maker", "POST", "/payouts", payoutBody(recipient, 100), "Idempotency-Key", "short"), 400, "invalid_idempotency_key")

	// Disabled while it waited, a payout can only be rejected. No new payout goes to it.
	waiting := c.do("maker", "POST", "/payouts", payoutBody(recipient, 3000))
	c.want(waiting, 201, "")
	id := waiting.Body["id"].(string)
	c.want(c.do("maker", "POST", "/recipients/"+recipient+"/disable", "{}"), 200, "")
	c.want(c.do("maker", "POST", "/payouts", payoutBody(recipient, 100)), 409, "recipient_disabled")
	c.want(c.do("checker", "POST", "/intents/"+id+"/approve", `{"reason":"ok"}`), 409, "recipient_disabled")
	c.want(c.do("checker", "POST", "/intents/"+id+"/reject", `{"reason":"Account closed"}`), 200, "")
	if typ, data := c.hook(id, "intent.rejected"); typ != "payout.failed" || data["status"] != "failed" || data["recipient"].(map[string]any)["state"] != nil {
		t.Fatal(typ, data)
	}
	if got := c.do("auditor", "GET", "/payouts/"+id, "").Body["recipient"].(map[string]any)["state"]; got != "disabled" {
		t.Fatal(got)
	}
	// A recipient and its payouts are never changed.
	if _, e := c.scoped("update cufs.intents set recipient_id=null where id=$1", id); e == nil {
		t.Fatal("the recipient of a payout was changed")
	}
	if _, e := c.scoped("insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,recipient_id) values($1,'sandbox','refund',1,'NGN','x','approval_pending','x',$2)", c.ID, recipient); e == nil {
		t.Fatal("a refund went to a recipient")
	}
}

func TestPayoutList(t *testing.T) {
	c := setup(t)
	a := c.payoutID()
	b := c.payoutID()
	plain := c.create("transfer") // to nobody: not a payout
	c.create("payment")
	list := c.do("auditor", "GET", "/payouts", "")
	c.want(list, 200, "")
	if list.Body["total"] != float64(2) || list.Body["items"].([]any)[0].(map[string]any)["id"] != b {
		t.Fatal(list.Body)
	}
	to := c.do("auditor", "GET", "/payouts/"+a, "").Body["recipient"].(map[string]any)["id"].(string)
	if mine := c.do("auditor", "GET", "/payouts?recipient="+to, ""); mine.Body["total"] != float64(1) {
		t.Fatal(mine.Body)
	}
	c.want(c.do("checker", "POST", "/intents/"+a+"/approve", `{"reason":"ok"}`), 200, "")
	if done := c.do("auditor", "GET", "/payouts?state=approved", ""); done.Body["total"] != float64(1) {
		t.Fatal(done.Body)
	}
	c.want(c.do("auditor", "GET", "/payouts/"+plain, ""), 404, "not_found")
	c.want(c.do("auditor", "GET", "/payouts?recipient=x", ""), 400, "invalid_filter")
	c.want(c.do("auditor", "GET", "/payouts?kind=payment", ""), 400, "invalid_filter")
	// Payouts show with the other transfers too, and say where they go.
	if all := c.do("auditor", "GET", "/intents?kind=transfer", ""); all.Body["total"] != float64(3) {
		t.Fatal(all.Body)
	}
	other := client{t, c.h, testdb.NewTenant(t, testdb.Migrator(t))}
	other.want(other.do("owner", "GET", "/payouts/"+a, ""), 404, "not_found")
	if n := other.do("owner", "GET", "/payouts", "").Body["total"]; n != float64(0) {
		t.Fatal(n)
	}
	// A shop can hear of payouts.
	c.want(c.do("developer", "POST", "/webhooks", `{"url":"https://hooks.example.com/payouts","events":["payout.succeeded","payout.failed"]}`), 201, "")
}
