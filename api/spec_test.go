package apispec

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJSON(t *testing.T) {
	data, e := JSON()
	if e != nil {
		t.Fatal(e)
	}
	var doc struct {
		OpenAPI    string                    `json:"openapi"`
		Servers    any                       `json:"servers"`
		Paths      map[string]map[string]any `json:"paths"`
		Components struct {
			SecuritySchemes map[string]any `json:"securitySchemes"`
		} `json:"components"`
	}
	if e = json.Unmarshal(data, &doc); e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.") || doc.Servers != nil || doc.Components.SecuritySchemes["bearerAuth"] == nil {
		t.Fatal(doc.OpenAPI, doc.Servers)
	}
	for _, path := range []string{"/v1/merchants/{tenant}/intents", "/v1/merchants/{tenant}/sandbox/scenarios", "/v1/merchants/{tenant}/recipients", "/v1/merchants/{tenant}/banks/resolve", "/v1/merchants/{tenant}/payouts", "/v1/merchants/{tenant}/cards/{id}/charge", "/v1/openapi.json"} {
		if doc.Paths[path] == nil {
			t.Error("missing " + path)
		}
	}
	// Anchors are resolved: a shared security list appears in full where it is used.
	if !strings.Contains(string(data), `"bearerAuth":[]`) {
		t.Fatal("security not resolved")
	}
}
