package api

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadiness(t *testing.T) {
	up := func(context.Context) error { return nil }
	down := func(context.Context) error { return errors.New("SECRET") }
	for _, c := range []struct {
		name          string
		redis, worker func(context.Context) error
		code          int
		want          string
	}{
		{"all connected", up, up, 200, `{"status":"ready","checks":{"redis":"connected","worker":"connected"}}`},
		{"optional down", up, down, 200, `{"status":"ready","checks":{"redis":"connected","worker":"down"}}`},
		{"required down", down, up, 503, `{"status":"not_ready","checks":{"redis":"down","worker":"connected"},"code":"not_ready","request_id":"`},
	} {
		var log bytes.Buffer
		s := testService(&log)
		s.Checks = []Check{{"redis", true, c.redis}, {"worker", false, c.worker}}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/health/ready", nil))
		if w.Code != c.code || !strings.HasPrefix(w.Body.String(), c.want) {
			t.Errorf("%s: got %d %s", c.name, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String()+log.String(), "SECRET") {
			t.Errorf("%s: raw error leaked", c.name)
		}
	}
}
