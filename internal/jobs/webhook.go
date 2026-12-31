package jobs

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// webhookQueue keeps slow shop servers away from everything else.
const webhookQueue = "webhooks"

// retries is the wait after each failed try: about three days in all, then the delivery is given up.
var retries = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 24 * time.Hour}

// WebhookSend sends one delivery. It carries only the IDs; the body is in the database.
type WebhookSend struct {
	TenantID   string `json:"tenant_id"`
	DeliveryID string `json:"delivery_id"`
}

func (WebhookSend) Kind() string { return "webhook_send_v1" }
func (WebhookSend) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: webhookQueue}
}

// Tries is how often a delivery is sent before it is given up.
var Tries = len(retries) + 1

// QueueWebhook queues a delivery in the caller's transaction, so it is sent only if the change is kept.
func (p Publisher) QueueWebhook(ctx context.Context, tx pgx.Tx, tenant, delivery string) error {
	_, e := p.Client.InsertTx(ctx, tx, WebhookSend{TenantID: tenant, DeliveryID: delivery}, nil)
	return e
}

// queueWebhooks makes the deliveries of an event and queues them, in the event's own transaction.
func queueWebhooks(ctx context.Context, tx pgx.Tx, queue *river.Client[pgx.Tx], tenant, event string) error {
	rows, e := tx.Query(ctx, "select id::text from cufs.queue_webhooks($1,$2) id", tenant, event)
	if e != nil {
		return e
	}
	ids, e := pgx.CollectRows(rows, pgx.RowTo[string])
	if e != nil || len(ids) == 0 {
		return e
	}
	batch := make([]river.InsertManyParams, len(ids))
	for i, id := range ids {
		batch[i] = river.InsertManyParams{Args: WebhookSend{TenantID: tenant, DeliveryID: id}}
	}
	_, e = queue.InsertManyTx(ctx, tx, batch)
	return e
}

// WebhookClient sends to the public internet only: the address is checked when connecting, after the name
// is looked up, so no name can lead to this network. No proxy, no redirects, a short time limit.
func WebhookClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, Control: func(network, address string, _ syscall.RawConn) error { return webhook.PublicOnly(network, address) }}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: nil, DialContext: dialer.DialContext, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second, MaxResponseHeaderBytes: 16 << 10,
			DisableKeepAlives: true, ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type WebhookWorker struct {
	river.WorkerDefaults[WebhookSend]
	Pool   *pgxpool.Pool
	Steps  secondstep.Key
	Client *http.Client
	Now    func() time.Time
}

func (w *WebhookWorker) Timeout(*river.Job[WebhookSend]) time.Duration { return 30 * time.Second }

func (w *WebhookWorker) Work(ctx context.Context, j *river.Job[WebhookSend]) error {
	a := j.Args
	if !financial.ValidID(a.TenantID) || !financial.ValidID(a.DeliveryID) {
		return river.JobCancel(telemetry.SafeError("invalid webhook delivery"))
	}
	var endpoint, url, nonce, payload string
	var previous *string
	var attempts int
	var enabled bool
	var key string
	var sealed, sealedPrevious []byte
	e := w.Pool.QueryRow(ctx, `select d.endpoint_id::text,d.url,d.secret_nonce,d.previous_nonce,d.payload,d.attempts,d.enabled,coalesce(k.key_id,''),k.sealed,k.sealed_previous
 from cufs.webhook_to_send($1,$2) d cross join cufs.webhook_keys($1,$2) k`, a.TenantID, a.DeliveryID).
		Scan(&endpoint, &url, &nonce, &previous, &payload, &attempts, &enabled, &key, &sealed, &sealedPrevious)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // finished already
	}
	if e != nil {
		return e
	}
	if !enabled {
		return w.record(ctx, a, nil, "endpoint disabled", 0, "failed", nil)
	}
	secret, e := w.Steps.WebhookSecretOf(key, endpoint, nonce, sealed)
	if e != nil {
		return e
	}
	secrets := []string{secret}
	if previous != nil {
		if secret, e = w.Steps.WebhookSecretOf(key, endpoint, *previous, sealedPrevious); e != nil {
			return e
		}
		secrets = append(secrets, secret)
	}
	status, problem, took := w.send(ctx, url, a.DeliveryID, []byte(payload), secrets)
	switch {
	case problem == "":
		return w.record(ctx, a, status, "", took, "delivered", nil)
	case attempts+1 >= Tries:
		return w.record(ctx, a, status, problem, took, "failed", nil)
	}
	// A shop's server being down is expected, not a fault here: the try is written down and the job waits.
	// The database counts the tries, so the queue's own count of failures stays for real faults.
	wait := retries[attempts]
	next := time.Now().Add(wait)
	if e := w.record(ctx, a, status, problem, took, "retrying", &next); e != nil {
		return e
	}
	return river.JobSnooze(wait)
}

// send makes one try. A 2xx answer is taken as received; anything else is a problem described for the logs.
func (w *WebhookWorker) send(ctx context.Context, url, delivery string, body []byte, secrets []string) (*int, string, int) {
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	start := time.Now()
	took := func() int { return int(min(time.Since(start).Milliseconds(), 600000)) }
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if e != nil {
		return nil, "invalid address", took()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "CosmicForge-Webhooks/1.0")
	req.Header.Set("CosmicForge-Signature", webhook.Sign(body, now(), secrets...))
	req.Header.Set("CosmicForge-Delivery", delivery)
	res, e := w.Client.Do(req)
	if e != nil {
		return nil, describe(e), took()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	res.Body.Close()
	status := res.StatusCode
	if status < 200 || status > 299 {
		return &status, fmt.Sprintf("answered %d", status), took()
	}
	return &status, "", took()
}

// describe says why a try failed, without repeating anything the shop's server sent.
func describe(e error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	switch {
	case errors.Is(e, webhook.ErrURL):
		return "address is not on the public internet"
	case errors.As(e, &dns):
		return "address not found"
	case errors.As(e, &cert):
		return "certificate not trusted"
	case errors.Is(e, context.DeadlineExceeded) || isTimeout(e):
		return "no answer within 10 seconds"
	}
	return "could not connect"
}
func isTimeout(e error) bool {
	var t interface{ Timeout() bool }
	return errors.As(e, &t) && t.Timeout()
}

func (w *WebhookWorker) record(ctx context.Context, a WebhookSend, status *int, problem string, took int, state string, next *time.Time) error {
	_, e := w.Pool.Exec(ctx, "select cufs.webhook_attempted($1,$2,$3,nullif($4,''),$5,$6,$7)", a.TenantID, a.DeliveryID, status, problem, took, state, next)
	return e
}
