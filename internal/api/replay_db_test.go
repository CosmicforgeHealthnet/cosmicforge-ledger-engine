package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func lately() string {
	now := time.Now().UTC()
	return fmt.Sprintf(`{"from":%q,"to":%q}`, now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
}

// paidOne is a payment that was made and confirmed.
func (c client) paidOne() string {
	c.t.Helper()
	id := c.create("payment")
	c.want(c.do("sandbox_operator", "POST", "/intents/"+id+"/simulate-confirm", ""), 200, "")
	return id
}
func (c client) again(hook, body string, deliveries int) {
	c.t.Helper()
	r := c.do("developer", "POST", "/webhooks/"+hook+"/replay", body)
	c.want(r, 202, "")
	if r.Body["deliveries"] != float64(deliveries) {
		c.t.Fatal(r.Body, deliveries)
	}
}

func TestAShopReplaysItsWebhooks(t *testing.T) {
	c := setup(t)
	early := c.paidOne() // before there was an endpoint
	hook := c.endpoint()
	c.again(hook, lately(), 1)
	c.again(hook, lately(), 0) // still being tried: it is not sent twice at the same time
	sent := c.deliveries("")
	if len(sent) != 1 || sent[0].(map[string]any)["event_type"] != "payment.succeeded" {
		t.Fatal(sent)
	}
	finish := func(id string) {
		t.Helper()
		if _, e := c.scoped("select count(*) from cufs.webhook_attempted($1,$2,200,null,12,'delivered',null)", c.ID, id); e != nil {
			t.Fatal(e)
		}
	}
	first := sent[0].(map[string]any)
	finish(first["id"].(string))
	late := c.paidOne()
	c.again(hook, `{"resource_id":"`+early+`"}`, 1)
	c.again(hook, `{"resource_id":"`+newID()+`"}`, 0)
	all := c.deliveries("")
	next := all[0].(map[string]any)
	if len(all) != 2 || next["event_id"] != first["event_id"] || next["id"] == first["id"] {
		t.Fatal(all)
	}
	c.again(hook, lately(), 1) // the early one is under way, so only the late one
	body := c.do("developer", "GET", "/webhook-deliveries/"+c.deliveries("")[0].(map[string]any)["id"].(string), "").Body["payload"].(map[string]any)
	if data := body["data"].(map[string]any); data["id"] != late || body["sequence"] != float64(2) || body["type"] != "payment.succeeded" {
		t.Fatal(body)
	}

	// Another shop's payment, and another shop's endpoint, do not exist here.
	other := client{t, c.h, testdb.NewTenant(t, testdb.Migrator(t))}
	other.want(other.do("developer", "POST", "/webhooks/"+hook+"/replay", lately()), 404, "not_found")
	other.again(other.endpoint(), `{"resource_id":"`+early+`"}`, 0)

	for _, bad := range []string{`{}`, `{"from":"2026-01-01T00:00:00Z"}`, `{"from":"2026-02-01T00:00:00Z","to":"2026-01-01T00:00:00Z"}`, `{"from":"2026-01-01T00:00:00Z","to":"2026-02-02T00:00:00Z"}`,
		`{"resource_id":"x"}`, `{"resource_id":"` + early + `","from":"2026-01-01T00:00:00Z"}`} {
		if r := c.do("developer", "POST", "/webhooks/"+hook+"/replay", bad); r.Code != 422 && r.Code != 400 {
			t.Error(bad, r.Code, r.Body)
		}
	}
	c.want(c.do("developer", "POST", "/webhooks/"+hook, `{"enabled":false}`), 200, "")
	c.want(c.do("developer", "POST", "/webhooks/"+hook+"/replay", lately()), 409, "endpoint_disabled")
}

func TestAReplayHasALimit(t *testing.T) {
	c := setup(t)
	hook, id := c.endpoint(), c.paidOne()
	if _, e := c.scoped(`with x as (insert into cufs.outbox(tenant_id,mode,event_type,aggregate_id) select $1,'sandbox','intent.sandbox_confirmed',$2 from generate_series(1,500) returning id) select count(*) from x`, c.ID, id); e != nil {
		t.Fatal(e)
	}
	c.want(c.do("developer", "POST", "/webhooks/"+hook+"/replay", `{"resource_id":"`+id+`"}`), 422, "too_many_events")
	if left := c.deliveries(""); len(left) != 0 {
		t.Fatal("some were made", len(left))
	}
	for range 10 { // the first one counted too
		c.do("developer", "POST", "/webhooks/"+hook+"/replay", `{"resource_id":"`+newID()+`"}`)
	}
	c.want(c.do("developer", "POST", "/webhooks/"+hook+"/replay", lately()), 429, "rate_limited")
}

func TestWhoMayReplayWebhooks(t *testing.T) {
	c := setup(t)
	hook := c.endpoint()
	c.everyRole([]access{{"POST", func() string { return "/webhooks/" + hook + "/replay" }, func() string { return `{"resource_id":"` + newID() + `"}` }, 202, []string{"owner", "developer"}}})
}

func TestStaffReplayTheEventsOfARecord(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	id := c.paidOne()
	treasury, support, security := s.staffMember("treasury_maker"), s.staffMember("support"), s.staffMember("security_admin")
	path := "events/" + c.ID + "/" + id
	r := support.ask(path)
	support.want(r, 200, "")
	items := r.Body["items"].([]any)
	if len(items) != 2 || items[1].(map[string]any)["type"] != "intent.sandbox_confirmed" || items[1].(map[string]any)["sequence"] != 2.0 || items[0].(map[string]any)["handled_at"] != nil {
		t.Fatal(items)
	}
	security.want(security.ask(path), 403, "forbidden")
	for _, w := range []worker{support, security, s.staffMember("auditor")} {
		w.want(w.act(path+"/replay", "reason", "x"), 403, "forbidden")
	}
	jobs := func() (n int) {
		if e := testdb.Migrator(t).QueryRow(context.Background(), "select count(*) from river_job where args->'event'->>'aggregate_id'=$1", id).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return
	}
	before := jobs()
	treasury.want(treasury.act(path+"/replay", "reason", ""), 422, "invalid_request")
	treasury.want(treasury.act("events/"+c.ID+"/"+newID()+"/replay", "reason", "x"), 404, "not_found")
	treasury.want(treasury.act("events/"+testdb.NewTenant(t, testdb.Migrator(t)).ID+"/"+id+"/replay", "reason", "x"), 404, "not_found")
	if jobs() != before {
		t.Fatal("something was queued")
	}
	done := treasury.act(path+"/replay", "reason", "The shop heard nothing")
	treasury.want(done, 202, "")
	if done.Body["events"] != 2.0 || jobs() != before+2 {
		t.Fatal(done.Body, before, jobs())
	}
	var by, note string
	if e := s.admin.QueryRow(t.Context(), "select staff_id::text,note from cufs.staff_events where action='event.replayed' and about=$1", id).Scan(&by, &note); e != nil || by != treasury.id || note != "The shop heard nothing" {
		t.Fatal(by, note, e)
	}
}

func TestStaffLookAtAMessageAgain(t *testing.T) {
	c, s := setup(t), newSite(t, "staging")
	event := testdb.Key()
	header, body := testdb.Bank("simulator").Tell(provider.Message{EventID: event, Kind: provider.AboutRequest, About: "nothing", Status: provider.Succeeded}, time.Now())
	c.want(c.told("simulator", header, string(body)), 200, "")
	var id string
	if e := s.admin.QueryRow(t.Context(), "select id::text from cufs.provider_messages where event_id=$1", event).Scan(&id); e != nil {
		t.Fatal(e)
	}
	one, path := s.staffMember("compliance"), "provider-messages/"+id+"/retry"
	one.want(one.act(path, "reason", "x"), 409, "conflict") // it is still waiting for its first look
	if _, e := s.admin.Exec(t.Context(), "select cufs.end_message($1,'unknown_request',null)", id); e != nil {
		t.Fatal(e)
	}
	for _, role := range []string{"support", "auditor", "security_admin"} {
		w := s.staffMember(role)
		w.want(w.act(path, "reason", "x"), 403, "forbidden")
	}
	one.want(one.act(path, "reason", strings.Repeat("x", 401)), 422, "invalid_request")
	one.want(one.act("provider-messages/"+newID()+"/retry", "reason", "x"), 404, "not_found")
	one.want(one.act(path, "reason", "We know it now"), 202, "")
	var state string
	var queued int
	if e := s.admin.QueryRow(t.Context(), "select state,(select count(*) from river_job where kind='provider_message_v1' and args->>'id'=$1) from cufs.provider_messages where id=$1::uuid", id).Scan(&state, &queued); e != nil || state != "received" || queued != 2 {
		t.Fatal(state, queued, e)
	}
	s.want(s.other().send("POST", "/v1/staff/"+path, `{"reason":"x"}`), 401, "unauthenticated")
}
