package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStrictJSON(t *testing.T) {
	var v struct {
		Value string `json:"value"`
	}
	for _, body := range []string{`{"value":"a","unexpected":true}`, `{"value":"a"} {"value":"b"}`} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		if decode(w, r, &v) {
			t.Fatal("accepted unexpected JSON")
		}
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
}
