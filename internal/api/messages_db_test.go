package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

func (c client) told(code string, header http.Header, body string) response {
	c.t.Helper()
	r := httptest.NewRequest("POST", "/v1/providers/"+code+"/webhooks", strings.NewReader(body))
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	out := response{Code: w.Code, Header: w.Header()}
	if e := json.Unmarshal(w.Body.Bytes(), &out.Body); e != nil {
		c.t.Fatal(e, w.Body)
	}
	return out
}

func TestOnlyAProviderCanTellUs(t *testing.T) {
	c := setup(t)
	bank := testdb.Bank("simulator")
	m := provider.Message{EventID: testdb.Key(), Kind: provider.AboutCredit, About: bank.CreditReference("9999999999", 100, "1"), Status: provider.Succeeded}
	header, body := bank.Tell(m, time.Now())
	c.want(c.told("simulator", http.Header{}, string(body)), 401, "invalid_signature")
	c.want(c.told("simulator", header, string(body)+" "), 401, "invalid_signature")
	c.want(c.told("standby", header, string(body)), 401, "invalid_signature") // each has a secret of its own
	c.want(c.told("nobody", header, string(body)), 404, "not_found")
	old, _ := bank.Tell(m, time.Now().Add(-time.Hour))
	c.want(c.told("simulator", old, string(body)), 401, "invalid_signature")
	var saved int
	count := func() int {
		if e := testdb.Migrator(t).QueryRow(t.Context(), "select count(*) from cufs.provider_messages where event_id=$1", m.EventID).Scan(&saved); e != nil {
			t.Fatal(e)
		}
		return saved
	}
	if count() != 0 {
		t.Fatal("something was saved")
	}
	for _, again := range []bool{false, true, true} {
		if r := c.told("simulator", header, string(body)); r.Code != 200 || r.Body["received"] != true || r.Body["duplicate"] != again {
			t.Fatal(r)
		}
	}
	if count() != 1 {
		t.Fatal(saved)
	}
	m.AmountMinor = 5
	header, body = bank.Tell(m, time.Now())
	c.want(c.told("simulator", header, string(body)), 409, "conflict")
	header, body = bank.Tell(provider.Message{Kind: provider.AboutCredit, About: "x"}, time.Now())
	c.want(c.told("simulator", header, string(body)), 422, "invalid_request")
	header, body = bank.Tell(provider.Message{EventID: testdb.Key(), Kind: provider.AboutCredit, About: "a\x00b"}, time.Now())
	c.want(c.told("simulator", header, string(body)), 422, "invalid_request")
	// What we do not use is taken, so that the provider does not send it for ever.
	header, body = bank.Tell(provider.Message{EventID: testdb.Key(), Kind: provider.AboutOther}, time.Now())
	c.want(c.told("simulator", header, string(body)), 200, "")
	c.want(c.told("simulator", header, strings.Repeat("x", 65<<10)), 413, "body_too_large")
}

func TestStaffSeeTheMessages(t *testing.T) {
	c := setup(t)
	bank := testdb.Bank("simulator")
	event := testdb.Key()
	header, body := bank.Tell(provider.Message{EventID: event, Kind: provider.AboutRequest, About: "a key", Status: provider.Failed, AmountMinor: 100, Currency: "NGN"}, time.Now())
	c.want(c.told("simulator", header, string(body)), 200, "")
	s := newSite(t, "staging")
	auditor, support := s.staffMember("auditor"), s.staffMember("support")
	support.want(support.ask("provider-messages"), 403, "forbidden")
	auditor.want(auditor.ask("provider-messages?state=lost"), 422, "invalid_request")
	r := auditor.ask("provider-messages")
	auditor.want(r, 200, "")
	for _, x := range r.Body["items"].([]any) {
		if x := x.(map[string]any); x["event_id"] == event {
			if x["status"] != "failed" || x["amount_minor"] != "100" || x["about"] != "a key" || len(x["digest"].(string)) != 64 {
				t.Fatal(x)
			}
			return
		}
	}
	t.Fatal("not in the list")
}
