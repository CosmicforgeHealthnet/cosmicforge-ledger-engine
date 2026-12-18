package telemetry

import (
	"fmt"
	"net/http"
	"sync/atomic"
)

type Metrics struct {
	Requests atomic.Uint64
	Failures atomic.Uint64
	Rejected atomic.Uint64
}

func (m *Metrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" || r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE cufs_http_requests_total counter\ncufs_http_requests_total %d\n# TYPE cufs_http_failed_total counter\ncufs_http_failed_total %d\n# TYPE cufs_http_rate_rejected_total counter\ncufs_http_rate_rejected_total %d\n", m.Requests.Load(), m.Failures.Load(), m.Rejected.Load())
}
