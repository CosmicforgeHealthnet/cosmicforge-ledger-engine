package api_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

var recipientNumber atomic.Int64

// recipientBody is a new account every time, at the first sandbox bank.
func recipientBody() string {
	return fmt.Sprintf(`{"bank_code":"%s","account_number":"01234%05d"}`, banks.List[0].Code, recipientNumber.Add(1))
}
func (c client) recipient() string {
	c.t.Helper()
	r := c.do("maker", "POST", "/recipients", recipientBody())
	c.want(r, 201, "")
	return r.Body["id"].(string)
}

func TestBankDirectory(t *testing.T) {
	c := setup(t)
	list := c.do("auditor", "GET", "/banks", "")
	c.want(list, 200, "")
	items := list.Body["items"].([]any)
	if len(items) != len(banks.List) || items[0].(map[string]any)["name"] != banks.List[0].Name {
		t.Fatal(list.Body)
	}
	code := banks.List[1].Code
	good := `{"bank_code":"` + code + `","account_number":"0123456789"}`
	first := c.do("maker", "POST", "/banks/resolve", good)
	c.want(first, 200, "")
	if first.Body["bank"] != banks.List[1].Name || first.Body["last4"] != "6789" || first.Body["account_name"] == "" || first.Body["account_number"] != nil {
		t.Fatal(first.Body)
	}
	if again := c.do("owner", "POST", "/banks/resolve", good); again.Body["account_name"] != first.Body["account_name"] {
		t.Fatal("the same account got another name", again.Body)
	}
	for _, x := range []struct{ name, body, problem string }{
		{"unknown bank", `{"bank_code":"044","account_number":"0123456789"}`, "invalid_bank_code"},
		{"short number", `{"bank_code":"` + code + `","account_number":"012345678"}`, "invalid_account_number"},
		{"letters", `{"bank_code":"` + code + `","account_number":"01234567ab"}`, "invalid_account_number"},
		{"no such account", `{"bank_code":"` + code + `","account_number":"` + banks.MissingAccount + `"}`, "account_not_found"},
	} {
		if r := c.do("maker", "POST", "/banks/resolve", x.body); r.Code != 422 || r.Body["code"] != x.problem {
			t.Errorf("%s: %d %v", x.name, r.Code, r.Body)
		}
	}
	silent := c.do("maker", "POST", "/banks/resolve", `{"bank_code":"`+code+`","account_number":"`+banks.SilentBank+`"}`)
	c.want(silent, 503, "bank_unavailable")
	if silent.Header.Get("Retry-After") != "30" {
		t.Fatal(silent.Header)
	}
	c.want(c.do("maker", "POST", "/banks/resolve", `{"bank_code":"`+code+`","account_number":"0123456789","name":"x"}`), 400, "invalid_json")
}

func TestRecipients(t *testing.T) {
	c := setup(t)
	bank := banks.List[2]
	in := `{"bank_code":"` + bank.Code + `","account_number":"0123454821","reference":"seller:42"}`
	made := c.do("maker", "POST", "/recipients", in)
	c.want(made, 201, "")
	r := made.Body
	name, _ := banks.Resolve(bank, "0123454821")
	if r["bank"] != bank.Name || r["bank_code"] != bank.Code || r["account_name"] != name || r["last4"] != "4821" || r["reference"] != "seller:42" ||
		r["state"] != "active" || r["currency"] != "NGN" || r["disabled_at"] != nil || r["account_number"] != nil {
		t.Fatal(r)
	}
	id := r["id"].(string)
	// The same reference and account again gives the same recipient: a shop can repeat the call.
	again := c.do("owner", "POST", "/recipients", in)
	c.want(again, 200, "")
	if again.Body["id"] != id {
		t.Fatal(again.Body)
	}
	c.want(c.do("maker", "POST", "/recipients", strings.Replace(in, "0123454821", "0123454822", 1)), 409, "recipient_reference_in_use")
	// Without a reference every call adds one.
	c.recipient()
	c.recipient()

	list := c.do("auditor", "GET", "/recipients", "")
	c.want(list, 200, "")
	if list.Body["total"] != float64(3) || list.Body["items"].([]any)[2].(map[string]any)["id"] != id {
		t.Fatal(list.Body)
	}
	found := c.do("auditor", "GET", "/recipients?reference=seller:42", "")
	if found.Body["total"] != float64(1) || found.Body["items"].([]any)[0].(map[string]any)["id"] != id {
		t.Fatal(found.Body)
	}
	if paged := c.do("auditor", "GET", "/recipients?limit=1&offset=1", ""); len(paged.Body["items"].([]any)) != 1 || paged.Body["limit"] != float64(1) || paged.Body["offset"] != float64(1) {
		t.Fatal(paged.Body)
	}
	for q, problem := range map[string]string{"?state=closed": "invalid_filter", "?reference=a%20b": "invalid_filter", "?kind=payment": "invalid_filter", "?limit=0": "invalid_pagination"} {
		c.want(c.do("auditor", "GET", "/recipients"+q, ""), 400, problem)
	}
	c.want(c.do("auditor", "GET", "/recipients/"+id, ""), 200, "")

	// Disabled, the reference is free for the seller's new account. Disabling again changes nothing.
	off := c.do("maker", "POST", "/recipients/"+id+"/disable", "{}")
	c.want(off, 200, "")
	if off.Body["state"] != "disabled" || off.Body["disabled_at"] == nil {
		t.Fatal(off.Body)
	}
	c.want(c.do("owner", "POST", "/recipients/"+id+"/disable", "{}"), 200, "")
	c.want(c.do("maker", "POST", "/recipients", strings.Replace(in, "0123454821", "0123454822", 1)), 201, "")
	if n := c.do("auditor", "GET", "/recipients?state=disabled", "").Body["total"]; n != float64(1) {
		t.Fatal(n)
	}
	if n, e := c.scoped(`select count(*) from cufs.audit_events where action in ('recipient.created','recipient.disabled')`); e != nil || n != 5 {
		t.Fatal("changes are recorded", n, e)
	}
	// Only the last four digits are kept.
	for _, table := range []string{"recipients", "audit_events", "outbox"} {
		if n, e := c.scoped(`select count(*) from cufs.` + table + ` x where strpos(x::text,'012345482')>0`); e != nil || n != 0 {
			t.Fatal(table, n, e)
		}
	}

	for _, x := range []struct{ name, body, problem string }{
		{"bad reference", `{"bank_code":"` + bank.Code + `","account_number":"0123454821","reference":"has space"}`, "invalid_reference"},
		{"unknown bank", `{"bank_code":"000000","account_number":"0123454821"}`, "invalid_bank_code"},
		{"no such account", `{"bank_code":"` + bank.Code + `","account_number":"` + banks.MissingAccount + `"}`, "account_not_found"},
	} {
		if r := c.do("maker", "POST", "/recipients", x.body); r.Code != 422 || r.Body["code"] != x.problem {
			t.Errorf("%s: %d %v", x.name, r.Code, r.Body)
		}
	}
	c.want(c.do("maker", "POST", "/recipients/"+testdb.Key()[:8]+"/disable", "{}"), 404, "not_found")

	other := client{t, c.h, testdb.NewTenant(t, testdb.Migrator(t))}
	other.want(other.do("owner", "GET", "/recipients/"+id, ""), 404, "not_found")
	other.want(other.do("owner", "POST", "/recipients/"+id+"/disable", "{}"), 404, "not_found")
	if n := other.do("owner", "GET", "/recipients", "").Body["total"]; n != float64(0) {
		t.Fatal(n)
	}
}

// A recipient is never changed or removed, and a disabled one stays disabled.
func TestRecipientsAreKept(t *testing.T) {
	c := setup(t)
	id := c.recipient()
	for _, q := range []string{
		"update cufs.recipients set holder='Someone Else' where id=$1",
		"update cufs.recipients set last4='0000' where id=$1",
		"delete from cufs.recipients where id=$1",
	} {
		if _, e := c.scoped(q, id); e == nil {
			t.Errorf("%s was allowed", q)
		}
	}
	c.want(c.do("maker", "POST", "/recipients/"+id+"/disable", "{}"), 200, "")
	if _, e := c.scoped("update cufs.recipients set state='active',disabled_by=null,disabled_at=null where id=$1", id); e == nil {
		t.Fatal("a disabled recipient came back")
	}
}

func TestRecipientsFromAShopServer(t *testing.T) {
	c := setup(t)
	secret, _ := c.newKey(c.app("Marketplace"), "secret", "Server")
	c.want(c.with(secret, "GET", "/banks", ""), 200, "")
	c.want(c.with(secret, "POST", "/banks/resolve", `{"bank_code":"`+banks.List[0].Code+`","account_number":"0123456789"}`), 200, "")
	made := c.with(secret, "POST", "/recipients", recipientBody())
	c.want(made, 201, "")
	if by, _ := made.Body["created_by"].(string); len(by) != 64 {
		t.Fatal(made.Body)
	}
	id := made.Body["id"].(string)
	c.want(c.with(secret, "GET", "/recipients/"+id, ""), 200, "")
	c.want(c.with(secret, "POST", "/recipients/"+id+"/disable", "{}"), 200, "")
}

func TestRecipientsNeedARecentCode(t *testing.T) {
	s := newSite(t, "local")
	email := s.person()
	shop, e := store.Merchants{Pool: s.admin}.Create(context.Background(), "Ada Market", email)
	if e != nil {
		t.Fatal(e)
	}
	base := "/v1/merchants/" + shop.ID
	s.want(s.signIn(email, goodPassword), 200, "")
	s.stale()
	s.want(s.send("POST", base+"/recipients", recipientBody()), 403, "second_step_required")
	s.want(s.send("POST", base+"/banks/resolve", `{"bank_code":"`+banks.List[0].Code+`","account_number":"0123456789"}`), 200, "")
	s.stepUp()
	made := s.send("POST", base+"/recipients", recipientBody())
	s.want(made, 201, "")
	s.stale()
	s.want(s.send("POST", base+"/recipients/"+made.Body["id"].(string)+"/disable", "{}"), 403, "second_step_required")
}

// One person can have several payout accounts. Whose a recipient is can be told once, and never changed.
func TestWhoseARecipientIs(t *testing.T) {
	c := setup(t)
	bank := banks.List[0].Code
	body := func(number, reference, subject string) string {
		return fmt.Sprintf(`{"bank_code":"%s","account_number":"%s","reference":"%s","subject_ref":"%s"}`, bank, number, reference, subject)
	}
	first := c.do("maker", "POST", "/recipients", body("0123454821", "acc-1", "user-1"))
	c.want(first, 201, "")
	c.want(c.do("maker", "POST", "/recipients", body("0123454822", "acc-2", "user-1")), 201, "")
	if first.Body["subject_ref"] != "user-1" || first.Body["reference"] != "acc-1" {
		t.Fatal(first.Body)
	}
	if n := c.do("auditor", "GET", "/recipients?subject_ref=user-1", "").Body["total"]; n != 2.0 {
		t.Fatal(n)
	}
	c.want(c.do("auditor", "GET", "/recipients?subject_ref=a%20b", ""), 400, "invalid_filter")
	c.want(c.do("maker", "POST", "/recipients", body("0123454823", "acc-3", "ada@example.com")), 422, "invalid_subject_ref")

	old := strings.Replace(body("0123454824", "acc-4", ""), `,"subject_ref":""`, "", 1)
	made := c.do("maker", "POST", "/recipients", old)
	c.want(made, 201, "")
	if made.Body["subject_ref"] != nil {
		t.Fatal(made.Body)
	}
	for _, x := range []string{body("0123454824", "acc-4", "user-2"), body("0123454824", "acc-4", "user-2"), old} {
		r := c.do("maker", "POST", "/recipients", x)
		c.want(r, 200, "")
		if r.Body["id"] != made.Body["id"] || r.Body["subject_ref"] != "user-2" {
			t.Fatal(r.Body)
		}
	}
	c.want(c.do("maker", "POST", "/recipients", body("0123454824", "acc-4", "user-3")), 409, "recipient_reference_in_use")
	if n, e := c.scoped(`select count(*) from cufs.audit_events where action='recipient.person_set'`); e != nil || n != 1 {
		t.Fatal("told once", n, e)
	}
	id := made.Body["id"].(string)
	for _, q := range []string{"update cufs.recipients set subject_ref='user-3' where id=$1", "update cufs.recipients set subject_ref=null where id=$1"} {
		if _, e := c.scoped(q, id); e == nil {
			t.Error(q)
		}
	}
	plain := c.recipient()
	if _, e := c.scoped("update cufs.recipients set subject_ref='user-3',holder='Someone Else' where id=$1", plain); e == nil {
		t.Error("nothing else changes with it")
	}
	c.want(c.do("maker", "POST", "/recipients/"+plain+"/disable", "{}"), 200, "")
	if _, e := c.scoped("update cufs.recipients set subject_ref='user-3' where id=$1", plain); e == nil {
		t.Error("a disabled recipient stays as it is")
	}
}
