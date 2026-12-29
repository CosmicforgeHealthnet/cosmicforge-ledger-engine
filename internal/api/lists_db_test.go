package api_test

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func (c client) made(role, path, body string) map[string]any {
	c.t.Helper()
	r := c.do(role, "POST", path, body)
	if r.Code != 200 && r.Code != 201 {
		c.t.Fatal(path, body, r.Code, r.Body)
	}
	return r.Body
}

// found gives the references on a page, sorted, and checks the total.
func (c client) found(query string) []string {
	c.t.Helper()
	r := c.do("auditor", "GET", "/intents?"+query, "")
	if r.Code != 200 {
		c.t.Fatal(query, r.Code, r.Body)
	}
	out := []string{}
	for _, x := range r.Body["items"].([]any) {
		out = append(out, x.(map[string]any)["reference"].(string))
	}
	if r.Body["total"] != float64(len(out)) {
		c.t.Fatal(query, "total", r.Body["total"], out)
	}
	slices.Sort(out)
	return out
}
func TestRecordsAreFilteredAndAddedUp(t *testing.T) {
	c := setup(t)
	store, app := c.made("owner", "/applications", `{"value":"Online store"}`)["id"].(string), c.made("owner", "/applications", `{"value":"Mobile app"}`)["id"].(string)
	ada := c.made("owner", "/customers", `{"value":"CUST-0182"}`)["id"].(string)
	c.made("owner", "/customers", `{"value":"CUST-0183"}`)
	pay := func(reference string, naira int, details string) string {
		return c.made("maker", "/intents", fmt.Sprintf(`{"kind":"payment","amount_minor":%d,"currency":"NGN","reference":"%s"%s}`, naira*100, reference, details))["id"].(string)
	}
	a := pay("ORD-A", 1000, `,"channel":"card","application_id":"`+store+`","customer_id":"`+ada+`"`)
	b := pay("ORD-B", 500, `,"channel":"bank_transfer","application_id":"`+app+`","customer_id":"`+ada+`"`)
	f := pay("ORD-F", 70, `,"channel":"card"`)
	pay("ORD-P", 30, "")
	c.made("sandbox_operator", "/intents/"+a+"/simulate-confirm", "{}")
	c.made("sandbox_operator", "/intents/"+b+"/simulate-confirm", "{}")
	if x := c.made("sandbox_operator", "/intents/"+f+"/simulate-fail", "{}"); x["state"] != "sandbox_failed" {
		t.Fatal(x)
	}
	// Failing again changes nothing, and a failed payment can never succeed later.
	c.made("sandbox_operator", "/intents/"+f+"/simulate-fail", "{}")
	for _, x := range [][2]string{{f, "confirm"}, {a, "fail"}} {
		if r := c.do("sandbox_operator", "POST", "/intents/"+x[0]+"/simulate-"+x[1], "{}"); r.Code != 409 {
			t.Fatal(x, r.Code)
		}
	}
	if r := c.do("maker", "POST", "/intents/"+b+"/simulate-fail", "{}"); r.Code != 403 {
		t.Fatal(r.Code)
	}
	refund := func(reference, payment string, naira int) string {
		return c.made("maker", "/intents", fmt.Sprintf(`{"kind":"refund","amount_minor":%d,"currency":"NGN","reference":"%s","payment_id":"%s","reason":"Duplicate item"}`, naira*100, reference, payment))["id"].(string)
	}
	part, full := refund("REF-PART", a, 300), refund("REF-FULL", b, 500)
	refund("REF-WAIT", a, 100)
	c.made("checker", "/intents/"+part+"/approve", `{"reason":"Checked"}`)
	testdb.Execute(t, c.ID, part)
	c.made("checker", "/intents/"+full+"/reject", `{"reason":"No"}`)
	testdb.Fund(t, testdb.Migrator(t), c.ID, 60100)
	c.made("maker", "/intents", `{"kind":"transfer","amount_minor":100,"currency":"NGN","reference":"TRF-1","reason":"Rent"}`)

	today, tomorrow := time.Now().UTC().Add(time.Hour).Format(time.DateOnly), time.Now().UTC().Add(25*time.Hour).Format(time.DateOnly)
	for query, want := range map[string]string{
		"kind=payment&from=" + today: "ORD-A ORD-B ORD-F ORD-P", "state=sandbox_failed": "ORD-F", "kind=payment&channel=card": "ORD-A ORD-F",
		"application=" + store: "ORD-A REF-PART REF-WAIT", "customer=" + ada: "ORD-A ORD-B", "kind=payment&q=cust-018": "ORD-A ORD-B",
		"q=ord-p": "ORD-P", "q=PAY-" + strings.ToUpper(b[:8]): "ORD-B REF-FULL", "q=" + url.QueryEscape("%"): "", "q=" + url.QueryEscape("' or 1=1 --"): "",
		"kind=payment&min=50000&from=" + today: "ORD-A ORD-B", "kind=payment&max=49999": "ORD-F ORD-P", "size=full": "REF-FULL", "size=partial": "REF-PART REF-WAIT",
		"kind=transfer&from=" + today + "&to=" + today: "TRF-1", "from=" + tomorrow: "", "to=2020-01-01": "",
	} {
		if got := strings.Join(c.found(query), " "); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
	// A later page still knows the total.
	if r := c.do("owner", "GET", "/intents?kind=payment&limit=3&offset=3&from="+today, ""); len(r.Body["items"].([]any)) != 1 || r.Body["total"] != 4.0 {
		t.Fatal(r.Body)
	}
	for _, query := range []string{"kind=x", "state=x", "channel=cash", "application=x", "customer=x", "size=x", "from=2026-13-01", "to=x", "min=0", "max=x", "x=1", "q=a&q=b", "q=" + strings.Repeat("a", 101), "q=%00", "q=%ff"} {
		if r := c.do("owner", "GET", "/intents?"+query, ""); r.Code != 400 || r.Body["code"] != "invalid_filter" {
			t.Errorf("%s: %d %v", query, r.Code, r.Body)
		}
	}
	one := c.do("owner", "GET", "/intents/"+a, "").Body
	for name, want := range map[string]any{"application": "Online store", "customer": "CUST-0182", "channel": "card", "refunded_minor": 30000.0, "refund_pending_minor": 10000.0} {
		if one[name] != want {
			t.Errorf("%s: %v", name, one[name])
		}
	}
	one = c.do("owner", "GET", "/intents/"+part, "").Body
	if one["reason"] != "Duplicate item" || one["decision_reason"] != "Checked" || one["payment_amount_minor"] != 100000.0 || one["refunded_minor"] != nil {
		t.Error(one)
	}

	sum := c.do("auditor", "GET", "/summary?from="+today+"&to="+tomorrow, "").Body
	for name, want := range map[string]any{"confirmed": 2.0, "processing": 1.0, "failed": 1.0, "gross_minor": "150000", "refunds_minor": "30000", "fees_minor": "2250", "refund_count": 1.0, "pending_refunds": 1.0, "pending_transfers": 1.0} {
		if sum[name] != want {
			t.Errorf("%s: %v, want %v", name, sum[name], want)
		}
	}
	if got := fmt.Sprint(sum["channels"]); got != "[map[amount_minor:100000 channel:card] map[amount_minor:50000 channel:bank_transfer]]" {
		t.Error(got)
	}
	if got := fmt.Sprint(sum["days"]); got != "[map[day:"+today+" fees_minor:2250 gross_minor:150000 refunds_minor:30000] map[day:"+tomorrow+" fees_minor:0 gross_minor:0 refunds_minor:0]]" {
		t.Error(got)
	}
	if one := c.do("owner", "GET", "/summary?from="+today+"&to="+today+"&application="+app, "").Body; one["gross_minor"] != "50000" || one["refunds_minor"] != "0" {
		t.Error(one)
	}
	for _, query := range []string{"", "from=" + today, "from=" + tomorrow + "&to=" + today, "from=2020-01-01&to=" + today, "from=" + today + "&to=" + today + "&q=x"} {
		if r := c.do("owner", "GET", "/summary?"+query, ""); r.Code != 400 {
			t.Error(query, r.Code)
		}
	}

	list := c.do("owner", "GET", "/customers", "").Body
	first, second := list["items"].([]any)[0].(map[string]any), list["items"].([]any)[1].(map[string]any)
	if list["total"] != 2.0 || first["value"] != "CUST-0182" || first["paid_count"] != 2.0 || first["collected_minor"] != "150000" || first["refunded_minor"] != "30000" || first["last_activity"] == nil || second["last_activity"] != nil {
		t.Error(list)
	}
	if r := c.do("owner", "GET", "/customers?q=0183", "").Body; r["total"] != 1.0 {
		t.Error(r)
	}
}

// A payment cannot point at another shop's application or customer, and that shop sees nothing of this one.
func TestPaymentDetailsStayInsideTheShop(t *testing.T) {
	a, b := setup(t), setup(t)
	theirs := b.made("owner", "/customers", `{"value":"CUST-1"}`)["id"].(string)
	app := b.made("owner", "/applications", `{"value":"App"}`)["id"].(string)
	for _, details := range []string{`"customer_id":"` + theirs + `"`, `"application_id":"` + app + `"`} {
		if r := a.do("maker", "POST", "/intents", `{"kind":"payment","amount_minor":1,"currency":"NGN","reference":"X",`+details+`}`); r.Code != 404 {
			t.Error(r.Code, r.Body)
		}
	}
	if got := a.found("customer=" + theirs); len(got) != 0 {
		t.Error(got)
	}
	if r := a.do("owner", "GET", "/customers", "").Body; r["total"] != 0.0 {
		t.Error(r)
	}
}
