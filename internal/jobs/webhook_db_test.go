package jobs_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// receiver is a shop's server: it keeps what it is sent and answers with the status it is told to.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	got    []*http.Request
	bodies [][]byte
	status int
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{status: 200}
	r.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		b, _ := io.ReadAll(q.Body)
		r.mu.Lock()
		r.got, r.bodies = append(r.got, q), append(r.bodies, b)
		status := r.status
		r.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(r.Close)
	return r
}

// to gives what was sent to one host. Jobs of other tests share the queue and may reach this server too.
func (r *receiver) to(host string) (got []*http.Request, bodies [][]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, q := range r.got {
		if q.Host == host {
			got, bodies = append(got, q), append(bodies, r.bodies[i])
		}
	}
	return
}
func (r *receiver) count(host string) int {
	got, _ := r.to(host)
	return len(got)
}
func (r *receiver) all() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

// host is a name of the test's own.
func host() string { return strings.ToLower(testdb.Key()) + ".example.com" }

// client reaches the receiver whatever address is asked for, as public DNS would.
func (r *receiver) client() *http.Client {
	addr := r.Listener.Addr().String()
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
}

func (w *world) runWebhooks(c *http.Client) {
	w.t.Helper()
	q, e := jobs.Runner(w.worker, jobs.Options{Workers: 4, Mail: w.mail, WebURL: web, Steps: testdb.Steps(), Webhooks: c, Log: slog.New(slog.NewTextHandler(w.log, nil))})
	if e == nil {
		e = q.Start(w.ctx)
	}
	if e != nil {
		w.t.Fatal(e)
	}
	w.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = q.Stop(ctx)
	})
}
func (w *world) endpoint(url string, events ...string) store.Endpoint {
	w.t.Helper()
	ep, e := w.finance.CreateEndpoint(w.ctx, w.as(w.member("developer"), "developer"), store.EndpointInput{URL: &url, Events: &events})
	if e != nil {
		w.t.Fatal(e)
	}
	return ep
}
func (w *world) delivery(id string) (state string, attempts int, status *int, problem *string, next *time.Time) {
	w.t.Helper()
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		return tx.QueryRow(w.ctx, "select state,attempts,last_status,last_error,next_at from cufs.webhook_deliveries where id=$1", id).Scan(&state, &attempts, &status, &problem, &next)
	}); e != nil {
		w.t.Fatal(e)
	}
	return
}
func (w *world) count(q string, args ...any) (n int) {
	w.t.Helper()
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error { return tx.QueryRow(w.ctx, q, args...).Scan(&n) }); e != nil {
		w.t.Fatal(e)
	}
	return
}

func TestWebhooksAreSignedAndSentOnce(t *testing.T) {
	w := newWorld(t)
	r := newReceiver(t)
	at := host()
	ep := w.endpoint("https://"+at+"/cufs?shop=7", "payment.succeeded")
	w.runWebhooks(r.client())
	maker := w.member("maker")
	pay := w.create(maker, "maker", "payment")
	w.confirm(pay.ID)
	w.create(maker, "maker", "payment") // not paid: nothing to tell
	w.wait("the delivery", func() bool { return r.count(at) == 1 })
	got, bodies := r.to(at)
	q, b := got[0], bodies[0]
	if q.Method != "POST" || q.URL.Path != "/cufs" || q.URL.Query().Get("shop") != "7" || q.Header.Get("Content-Type") != "application/json" ||
		q.Header.Get("User-Agent") != "CosmicForge-Webhooks/1.0" || q.Header.Get("CosmicForge-Delivery") == "" {
		t.Fatalf("%v %v", q.URL, q.Header)
	}
	secret := testdb.Steps().WebhookSecret(ep.ID, ep.Nonce)
	if !webhook.Verify(b, q.Header.Get("CosmicForge-Signature"), secret, time.Now()) {
		t.Fatal("the signature does not verify")
	}
	var ev struct {
		ID, Type string
		Livemode bool
		Data     map[string]any
	}
	if e := json.Unmarshal(b, &ev); e != nil || ev.Type != "payment.succeeded" || !strings.HasPrefix(ev.ID, "evt_") || ev.Livemode ||
		ev.Data["id"] != pay.ID || ev.Data["amount_minor"] != float64(125050) || ev.Data["status"] != "succeeded" || ev.Data["object"] != "payment" {
		t.Fatalf("%s", b)
	}
	id := q.Header.Get("CosmicForge-Delivery")
	w.wait("recorded", func() bool { s, _, _, _, _ := w.delivery(id); return s == "delivered" })
	if s, n, status, _, _ := w.delivery(id); n != 1 || *status != 200 || s != "delivered" {
		t.Fatal(s, n)
	}
	// The event's job running again finds the delivery made: the shop is not told twice.
	var event string
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		return tx.QueryRow(w.ctx, "select event_id::text from cufs.webhook_deliveries where id=$1", id).Scan(&event)
	}); e != nil {
		t.Fatal(e)
	}
	if n := w.count("select count(*) from cufs.queue_webhooks($1,$2)", w.shop, event); n != 0 {
		t.Fatal("made again", n)
	}
	if strings.Contains(w.log.String(), "job failed") {
		t.Fatal(w.log)
	}
}

// work makes one try of a delivery.
func (w *world) work(c *http.Client, delivery string) error {
	x := &jobs.WebhookWorker{Pool: w.worker, Steps: testdb.Steps(), Client: c}
	return x.Work(w.ctx, &river.Job[jobs.WebhookSend]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 8},
		Args: jobs.WebhookSend{TenantID: w.shop, DeliveryID: delivery}})
}
func (w *world) scopedExec(q string, args ...any) {
	w.t.Helper()
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error { _, e := tx.Exec(w.ctx, q, args...); return e }); e != nil {
		w.t.Fatal(e)
	}
}
func (w *world) testEvent(ep store.Endpoint) string {
	w.t.Helper()
	id, e := w.finance.SendTestEvent(w.ctx, w.as(w.member("owner"), "owner"), ep.ID)
	if e != nil {
		w.t.Fatal(e)
	}
	return id
}

func TestFailedWebhooksAreTriedAgainThenGivenUp(t *testing.T) {
	w := newWorld(t)
	r := newReceiver(t)
	r.status = 500
	at := host()
	id := w.testEvent(w.endpoint("https://"+at+"/cufs", "payment.succeeded"))
	var later *river.JobSnoozeError
	if e := w.work(r.client(), id); !errors.As(e, &later) || later.Duration != time.Minute {
		t.Fatal("a failed try must be tried again a minute later", e)
	}
	state, n, status, problem, next := w.delivery(id)
	if state != "retrying" || n != 1 || *status != 500 || *problem != "answered 500" || next == nil || time.Until(*next) < 50*time.Second {
		t.Fatal(state, n, problem, next)
	}
	r.status = 302 // a redirect is not followed and not taken as received
	if e := w.work(r.client(), id); !errors.As(e, &later) || later.Duration != 5*time.Minute {
		t.Fatal(e)
	}
	w.scopedExec("update cufs.webhook_deliveries set attempts=$2 where id=$1", id, jobs.Tries-1)
	if e := w.work(r.client(), id); e != nil {
		t.Fatal("the last try ends the job", e)
	}
	if state, n, _, _, next = w.delivery(id); state != "failed" || n != jobs.Tries || next != nil {
		t.Fatal(state, n)
	}
	if e := w.work(r.client(), id); e != nil || r.count(at) != 3 || w.count("select count(*) from cufs.webhook_attempts where delivery_id=$1", id) != 3 {
		t.Fatal("a finished delivery was sent again", e)
	}
}

func TestWebhooksNeverReachPrivateAddresses(t *testing.T) {
	w := newWorld(t)
	r := newReceiver(t)
	ep := w.endpoint("https://hooks.example.com/cufs", "payment.succeeded")
	// Even if an address on this network got into the database, or a name pointed there, nothing is sent.
	if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
		_, e := tx.Exec(w.ctx, "update cufs.webhook_endpoints set url=$2 where id=$1", ep.ID, r.URL+"/cufs")
		return e
	}); e != nil {
		t.Fatal(e)
	}
	id := w.testEvent(ep)
	if e := w.work(jobs.WebhookClient(), id); e == nil {
		t.Fatal("sent to this network")
	}
	if _, _, status, problem, _ := w.delivery(id); r.all() != 0 || status != nil || *problem != "address is not on the public internet" {
		t.Fatal(r.all(), *problem)
	}
}

func TestTurningOffAndRotating(t *testing.T) {
	w := newWorld(t)
	r := newReceiver(t)
	owner := w.as(w.member("owner"), "owner")
	at := host()
	ep := w.endpoint("https://"+at+"/cufs", "payment.succeeded")
	old := testdb.Steps().WebhookSecret(ep.ID, ep.Nonce)
	rotated, e := w.finance.RotateEndpointSecret(w.ctx, owner, ep.ID, false)
	if e != nil || rotated.RotatingUntil == nil || rotated.Nonce == ep.Nonce {
		t.Fatal(e, rotated)
	}
	id := w.testEvent(ep)
	if e := w.work(r.client(), id); e != nil {
		t.Fatal(e)
	}
	got, bodies := r.to(at)
	h, b := got[0].Header.Get("CosmicForge-Signature"), bodies[0]
	if !webhook.Verify(b, h, old, time.Now()) || !webhook.Verify(b, h, testdb.Steps().WebhookSecret(ep.ID, rotated.Nonce), time.Now()) {
		t.Fatal("during a rotation both secrets sign")
	}
	if !strings.Contains(string(b), `"webhook.test"`) {
		t.Fatalf("%s", b)
	}
	// When a secret may have leaked, the old one stops at once.
	now, e := w.finance.RotateEndpointSecret(w.ctx, owner, ep.ID, true)
	if e != nil || now.RotatingUntil != nil {
		t.Fatal(e, now)
	}
	if e := w.work(r.client(), w.testEvent(ep)); e != nil {
		t.Fatal(e)
	}
	got, bodies = r.to(at)
	if h := got[1].Header.Get("CosmicForge-Signature"); strings.Count(h, "v1=") != 1 || webhook.Verify(bodies[1], h, old, time.Now()) {
		t.Fatal(h)
	}
	// Waiting deliveries of a turned off endpoint stop; it gets no test events either.
	waiting := w.testEvent(ep)
	off := false
	if _, e := w.finance.UpdateEndpoint(w.ctx, owner, ep.ID, store.EndpointInput{Enabled: &off}); e != nil {
		t.Fatal(e)
	}
	if e := w.work(r.client(), waiting); e != nil {
		t.Fatal(e)
	}
	if state, _, _, problem, _ := w.delivery(waiting); state != "failed" || *problem != "endpoint disabled" || r.count(at) != 2 {
		t.Fatal(state, problem)
	}
	if _, e := w.finance.SendTestEvent(w.ctx, owner, ep.ID); e != store.ErrConflict {
		t.Fatal(e)
	}
}

func TestTheRightEventsReachTheRightEndpoints(t *testing.T) {
	w := newWorld(t)
	r := newReceiver(t)
	at := host()
	pays := w.endpoint("https://"+at+"/hook", "payment.succeeded", "refund.succeeded")
	w.endpoint("https://"+host()+"/hook", "dispute.updated")
	off := w.endpoint("https://"+host()+"/hook", "payment.succeeded")
	no := false
	if _, e := w.finance.UpdateEndpoint(w.ctx, w.as(w.member("owner"), "owner"), off.ID, store.EndpointInput{Enabled: &no}); e != nil {
		t.Fatal(e)
	}
	w.runWebhooks(r.client())
	refund := w.create(w.member("maker"), "maker", "refund")
	w.decide(w.member("checker"), refund.ID, "approved")
	w.wait("payment and refund", func() bool { return r.count(at) == 2 })
	types := map[string]string{}
	got, bodies := r.to(at)
	for i, q := range got {
		var ev struct{ Type string }
		_ = json.Unmarshal(bodies[i], &ev)
		types[ev.Type] = q.Host
	}
	if len(types) != 2 || types["payment.succeeded"] == "" || types["refund.succeeded"] == "" {
		t.Fatal(types)
	}
	if n := w.count("select count(*) from cufs.webhook_deliveries where tenant_id=$1 and endpoint_id<>$2", w.shop, pays.ID); n != 0 {
		t.Fatal("sent to an endpoint that did not ask, or is off", n)
	}
}
