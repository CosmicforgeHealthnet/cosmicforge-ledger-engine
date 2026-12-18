package api

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5/pgconn"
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

func testService(log *bytes.Buffer) Service {
	return Service{Log: slog.New(slog.NewJSONHandler(log, nil)), Metrics: &telemetry.Metrics{}, Environment: "local"}
}
func TestInternalErrorIsLoggedWithoutRawText(t *testing.T) {
	var log bytes.Buffer
	s := testService(&log)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.respondErr(w, r, &pgconn.PgError{Code: "22021", Message: "SECRET"})
	})
	w := httptest.NewRecorder()
	s.middleware(mux).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/items/SECRET", nil))
	if w.Code != 500 || strings.Contains(w.Body.String(), "SECRET") {
		t.Fatal(w.Code, w.Body.String())
	}
	out := log.String()
	for _, want := range []string{"sqlstate=22021", "GET /items/{id}", w.Header().Get("X-Request-ID")} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, "SECRET") {
		t.Fatalf("log leaked raw data: %s", out)
	}
}
func TestPanicIsLogged(t *testing.T) {
	var log bytes.Buffer
	s := testService(&log)
	w := httptest.NewRecorder()
	s.middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("SECRET") })).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != 500 || !strings.Contains(log.String(), "server_test.go") || strings.Contains(log.String(), "SECRET") {
		t.Fatal(w.Code, log.String())
	}
}
