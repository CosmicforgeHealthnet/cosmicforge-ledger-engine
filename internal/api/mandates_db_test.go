package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

func mandateBody(member, action string) string {
	return `{"member_id":"` + member + `","action":"` + action + `","kind":"transfer","purpose":"While Ada is away","max_minor":1000,"total_minor":5000,"ends_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`
}

func TestLentPermissionThroughTheAPI(t *testing.T) {
	c := setup(t)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 100_000)
	secret, _ := c.newKey(c.app("Server"), "secret", "Server")
	c.want(c.do("maker", "POST", "/mandates", mandateBody("auditor", "ask")), 403, "forbidden")
	c.want(c.with(secret, "POST", "/mandates", mandateBody("auditor", "ask")), 403, "forbidden")
	c.want(c.do("owner", "POST", "/mandates", mandateBody("auditor", "everything")), 422, "invalid_mandate")
	c.want(c.do("owner", "POST", "/mandates", mandateBody("nobody", "ask")), 404, "member_not_found")
	key := testdb.Key()
	body := mandateBody("auditor", "ask")
	made := c.do("owner", "POST", "/mandates", body, "Idempotency-Key", key)
	c.want(made, 201, "")
	c.want(c.do("owner", "POST", "/mandates", body, "Idempotency-Key", key), 200, "")
	id := made.Body["id"].(string)
	if made.Body["state"] != "active" || made.Body["used_minor"] != float64(0) {
		t.Fatal(made.Body)
	}
	pay := func(amount string) string {
		return `{"amount_minor":` + amount + `,"currency":"NGN","recipient_id":"` + c.recipient() + `","mandate_id":"` + id + `"}`
	}
	c.want(c.with(secret, "POST", "/payouts", pay("100")), 403, "forbidden")
	c.want(c.do("developer", "POST", "/payouts", pay("100")), 404, "mandate_not_found")
	c.want(c.do("auditor", "POST", "/payouts", pay("1001")), 409, "mandate_amount")
	c.want(c.do("auditor", "POST", "/payouts", c.newPayout()), 403, "forbidden")
	asked := c.do("auditor", "POST", "/payouts", pay("1000"))
	c.want(asked, 201, "")
	if asked.Body["mandate_id"] != id {
		t.Fatal(asked.Body)
	}
	if got := c.do("auditor", "GET", "/mandates?lent=active", ""); got.Body["total"] != float64(1) || got.Body["items"].([]any)[0].(map[string]any)["used_minor"] != float64(1000) {
		t.Fatal(got.Body)
	}
	c.want(c.do("maker", "GET", "/mandates/"+id, ""), 404, "not_found")

	allow := c.do("owner", "POST", "/mandates", mandateBody("developer", "approve")).Body["id"].(string)
	path := "/intents/" + asked.Body["id"].(string)
	c.want(c.do("developer", "POST", path+"/approve", `{"reason":"ok"}`), 403, "forbidden")
	c.want(c.do("developer", "POST", path+"/approve", `{"reason":"ok","mandate_id":"x"}`), 404, "mandate_not_found")
	c.want(c.do("auditor", "POST", path+"/approve", `{"reason":"ok","mandate_id":"`+allow+`"}`), 403, "forbidden")
	c.want(c.do("developer", "POST", path+"/approve", `{"mandate_id":"`+allow+`"}`), 422, "invalid_reason")
	done := c.do("developer", "POST", path+"/approve", `{"reason":"ok","mandate_id":"`+allow+`"}`)
	c.want(done, 200, "")
	if done.Body["state"] != "approved" || done.Body["decision_mandate_id"] != allow {
		t.Fatal(done.Body)
	}
	c.want(c.do("owner", "POST", "/mandates/"+id+"/revoke", `{}`), 422, "invalid_reason")
	c.want(c.do("maker", "POST", "/mandates/"+id+"/revoke", `{"reason":"x"}`), 404, "not_found")
	c.want(c.do("owner", "POST", "/mandates/"+id+"/revoke", `{"reason":"Ada is back"}`), 200, "")
	c.want(c.do("auditor", "POST", "/payouts", pay("1")), 409, "mandate_revoked")
	c.want(c.do("owner", "POST", "/approval-rules", `{"kind":"transfer","levels":[{"from_minor":500,"approvers":2}],"reason":"x"}`), 201, "")
}

// With real accounts: the owner needs a fresh code, both people are told, and leaving the team ends it.
func TestLentPermissionToAColleague(t *testing.T) {
	s := newSite(t, "staging")
	shop, owner := s.shopOf()
	helper := s.person()
	s.add(shop, helper, "auditor")
	_, ids, _ := s.people(shop)
	made := s.send("POST", shop+"/mandates", mandateBody(ids[helper], "ask"), "Idempotency-Key", testdb.Key())
	s.want(made, 201, "")
	if made.Body["member_email"] != helper {
		t.Fatal(made.Body)
	}
	id, tenant := made.Body["id"].(string), shop[len("/v1/merchants/"):]
	told := func(typ, email, title string) {
		t.Helper()
		if e := store.Scoped(context.Background(), s.admin, tenant, func(tx pgx.Tx) error {
			_, e := tx.Exec(context.Background(), "select cufs.notify_event($1,o.id) from cufs.outbox o where o.event_type=$2 and o.aggregate_id=$3", tenant, typ, id)
			return e
		}); e != nil {
			t.Fatal(e)
		}
		var got, others int
		if e := s.admin.QueryRow(context.Background(), `select count(*) filter (where a.email=$2 and n.title=$3),count(*) filter (where a.email<>$2 and n.title=$3)
   from cufs.notifications n join cufs.accounts a on a.id=n.account_id where n.tenant_id=$1`, tenant, email, title).Scan(&got, &others); e != nil || got != 1 || others != 0 {
			t.Fatal(typ, got, others, e)
		}
	}
	told("mandate.given", helper, "You were lent a permission")
	s.want(s.signIn(helper, goodPassword), 200, "")
	if r := s.send("GET", shop+"/mandates", ""); r.Body["total"] != float64(1) || r.Body["items"].([]any)[0].(map[string]any)["member_email"] != nil {
		t.Fatal(r.Body)
	}
	mine := s.send("POST", "/v1/me/data", "{}")
	s.want(mine, 200, "")
	if got := text(mine.Body); !strings.Contains(got, `"purpose":"While Ada is away"`) {
		t.Fatal(got)
	}
	s.want(s.send("POST", shop+"/mandates/"+id+"/revoke", `{"reason":"I am away too"}`), 200, "")
	told("mandate.revoked", owner, "A lent permission was taken back")

	s.want(s.signIn(owner, goodPassword), 200, "")
	next := s.send("POST", shop+"/mandates", mandateBody(ids[helper], "ask"), "Idempotency-Key", testdb.Key())
	s.want(next, 201, "")
	if e := (store.Merchants{Pool: s.admin}).RemoveMember(context.Background(), tenant, helper); e != nil {
		t.Fatal(e)
	}
	got := s.send("GET", shop+"/mandates/"+next.Body["id"].(string), "")
	if got.Body["state"] != "revoked" || !strings.Contains(got.Body["revoke_reason"].(string), "left the team") {
		t.Fatal(got.Body)
	}
}
