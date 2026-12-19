package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type testDirectory struct{}

func (testDirectory) LocalToken(context.Context, string, string) (Principal, error) {
	return Principal{}, ErrUnauthenticated
}
func (testDirectory) Membership(_ context.Context, iss, sub, tenant string) (Principal, error) {
	return Principal{Issuer: iss, Subject: sub, TenantID: tenant, Role: "maker"}, nil
}
func (testDirectory) LocalMerchants(context.Context, string) (Principal, []Merchant, error) {
	return Principal{}, nil, ErrUnauthenticated
}
func (testDirectory) MerchantsOf(_ context.Context, iss, sub string) ([]Merchant, error) {
	return []Merchant{{ID: iss, Name: sub}}, nil
}
func TestRoles(t *testing.T) {
	if (Principal{Role: "maker"}).Allows("approve") {
		t.Fatal("maker can approve")
	}
	if !(Principal{Role: "checker"}).Allows("approve") {
		t.Fatal("checker cannot approve")
	}
	if (Principal{Role: "auditor"}).Allows("create") {
		t.Fatal("auditor can create")
	}
	if (Principal{Role: "unknown"}).Allows("read") {
		t.Fatal("unknown role allowed")
	}
}
func TestIntrospection(t *testing.T) {
	for _, aud := range []string{"cufs", "other"} {
		t.Run(aud, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					t.Error("expected POST")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "test-sub", "iss": "https://issuer.example", "aud": aud, "exp": time.Now().Add(time.Minute).Unix()})
			}))
			defer s.Close()
			a := Introspector{Directory: testDirectory{}, Endpoint: s.URL, Issuer: "https://issuer.example", Audience: "cufs", ClientID: "test", Secret: "secret", HTTP: s.Client()}
			_, e := a.Verify(context.Background(), "test-token-123456789", "tenant")
			if aud == "cufs" && e != nil {
				t.Fatal(e)
			}
			if aud != "cufs" && e == nil {
				t.Fatal("wrong audience accepted")
			}
			_, list, e := a.Merchants(context.Background(), "test-token-123456789")
			if aud == "cufs" && (e != nil || len(list) != 1 || list[0] != (Merchant{ID: "https://issuer.example", Name: "test-sub"})) {
				t.Fatal(list, e)
			}
			if aud != "cufs" && (e == nil || list != nil) {
				t.Fatal("wrong audience listed merchants")
			}
		})
	}
}
