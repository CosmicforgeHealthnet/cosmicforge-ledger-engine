package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/checkout"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// ErrDeliveryOpen means the delivery is still being tried; it can be sent again once it has finished.
var ErrDeliveryOpen = errors.New("delivery still being tried")

// ErrEndpointOff means the endpoint is disabled, so nothing is sent to it.
var ErrEndpointOff = errors.New("endpoint disabled")

// Delivery is one event sent, or being sent, to one endpoint.
type Delivery struct {
	ID          string     `json:"id"`
	EventID     string     `json:"event_id"` // as the shop's server sees it: evt_…
	EventType   string     `json:"event_type"`
	ResourceID  *string    `json:"resource_id"`
	EndpointID  string     `json:"endpoint_id"`
	EndpointURL string     `json:"endpoint_url"`
	State       string     `json:"state"`
	Attempts    int        `json:"attempts"`
	LastStatus  *int       `json:"last_status"`
	LastError   *string    `json:"last_error"`
	NextAt      *time.Time `json:"next_at"`
	CreatedAt   time.Time  `json:"created_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	RetryOf     *string    `json:"retry_of"`
}

// Try is one try of a delivery and what came back.
type Try struct {
	N          int       `json:"n"`
	At         time.Time `json:"at"`
	Status     *int      `json:"status"`
	Error      *string   `json:"error"`
	DurationMS int       `json:"duration_ms"`
}

// DeliveryDetail is a delivery with its tries and its body, with the customer's email masked.
type DeliveryDetail struct {
	Delivery
	Tries   []Try          `json:"tries"`
	Payload map[string]any `json:"payload"`
}

// DeliveryFilter chooses deliveries. Query is an event, resource or delivery ID, or the start of one.
type DeliveryFilter struct {
	State, Endpoint, Query, From, To string
	Limit, Offset                    int
}

const deliveryColumns = `d.id::text,coalesce(d.payload->>'id',''),d.event_type,d.resource_id::text,d.endpoint_id::text,e.url,d.state,d.attempts,
 d.last_status,d.last_error,d.next_at,d.created_at,d.finished_at,d.retry_of::text`
const deliveryFrom = ` from cufs.webhook_deliveries d join cufs.webhook_endpoints e on (e.tenant_id,e.mode,e.id)=(d.tenant_id,d.mode,d.endpoint_id)`

func scanDelivery(row pgx.Row) (d Delivery, e error) {
	e = row.Scan(&d.ID, &d.EventID, &d.EventType, &d.ResourceID, &d.EndpointID, &d.EndpointURL, &d.State, &d.Attempts,
		&d.LastStatus, &d.LastError, &d.NextAt, &d.CreatedAt, &d.FinishedAt, &d.RetryOf)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return
}

var idStart = regexp.MustCompile(`^[0-9a-f]{4,32}$`)

// idOf reads what people paste or see: evt_… as sent, EVT-1A2B3C4D or PAY-… as the console shows it, or a whole
// UUID with or without dashes. It gives the start of a UUID as Postgres writes one.
func idOf(q string) (string, bool) {
	q = strings.ToLower(strings.TrimSpace(q))
	for _, prefix := range []string{"evt_", "evt-", "test-", "pay-", "rfd-", "trf-", "bch-", "dsp-"} {
		if strings.HasPrefix(q, prefix) {
			q = q[len(prefix):]
			break
		}
	}
	q = strings.ReplaceAll(q, "-", "")
	if !idStart.MatchString(q) {
		return "", false
	}
	var out strings.Builder
	for i, c := range q {
		if i == 8 || i == 12 || i == 16 || i == 20 {
			out.WriteByte('-')
		}
		out.WriteRune(c)
	}
	return out.String(), true
}

func (f DeliveryFilter) where(tenant string) (string, []any) {
	parts, args := []string{"d.tenant_id=$1", "d.mode='sandbox'"}, []any{tenant}
	add := func(condition string, value any) {
		args = append(args, value)
		parts = append(parts, strings.ReplaceAll(condition, "?", fmt.Sprintf("$%d", len(args))))
	}
	const day = "(d.created_at at time zone 'Africa/Lagos')::date"
	for _, x := range []struct{ condition, value string }{
		{"d.state=?", f.State}, {"d.endpoint_id=?::uuid", f.Endpoint}, {day + ">=?::date", f.From}, {day + "<=?::date", f.To},
	} {
		if x.value != "" {
			add(x.condition, x.value)
		}
	}
	if f.Query != "" {
		id, ok := idOf(f.Query)
		if !ok {
			parts = append(parts, "false") // only IDs are searched
		} else {
			// A resend has no event row of its own, so the event is found by the id in the body: evt_ and no dashes.
			args = append(args, id, "evt_"+strings.ReplaceAll(id, "-", ""))
			parts = append(parts, fmt.Sprintf("(starts_with(d.payload->>'id',$%[2]d) or starts_with(d.resource_id::text,$%[1]d) or starts_with(d.id::text,$%[1]d))", len(args)-1, len(args)))
		}
	}
	return strings.Join(parts, " and "), args
}

// Deliveries lists deliveries, newest first, with how many match in all.
func (f Financial) Deliveries(ctx context.Context, p identity.Principal, filter DeliveryFilter) (out []Delivery, total int, e error) {
	out = []Delivery{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	where, args := filter.where(p.TenantID)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*)"+deliveryFrom+" where "+where, args...).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, "select "+deliveryColumns+deliveryFrom+" where "+where+
			fmt.Sprintf(" order by d.created_at desc, d.id desc limit %d offset %d", filter.Limit, filter.Offset), args...)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Delivery, error) { return scanDelivery(r) })
		return e
	})
	return
}

// mask hides most of a customer's email in a body that people look at. The shop's server got it whole.
func mask(payload []byte) map[string]any {
	var out map[string]any
	if json.Unmarshal(payload, &out) != nil {
		return map[string]any{}
	}
	if data, ok := out["data"].(map[string]any); ok {
		if email, ok := data["customer_email"].(string); ok && email != "" {
			data["customer_email"] = checkout.MaskEmail(email)
		}
	}
	return out
}

// DeliveryDetail gives one delivery with every try and its body.
func (f Financial) Delivery(ctx context.Context, p identity.Principal, id string) (out DeliveryDetail, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var x error
		if out.Delivery, x = scanDelivery(tx.QueryRow(ctx, "select "+deliveryColumns+deliveryFrom+" where d.tenant_id=$1 and d.mode='sandbox' and d.id=$2", p.TenantID, id)); x != nil {
			return x
		}
		var payload []byte
		if x = tx.QueryRow(ctx, "select payload::text from cufs.webhook_deliveries where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id).Scan(&payload); x != nil {
			return x
		}
		out.Payload = mask(payload)
		rows, x := tx.Query(ctx, "select n,at,status,error,duration_ms from cufs.webhook_attempts where tenant_id=$1 and mode='sandbox' and delivery_id=$2 order by n", p.TenantID, id)
		if x != nil {
			return x
		}
		out.Tries, x = pgx.CollectRows(rows, pgx.RowToStructByPos[Try])
		return x
	})
	return
}

// RetryDelivery sends a finished delivery again, as a new delivery with the same body. It moves no money:
// it only tells the shop's server again. The endpoint must be on.
func (f Financial) RetryDelivery(ctx context.Context, p identity.Principal, id string) (out Delivery, e error) {
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	q, ok := f.Publisher.(WebhookQueue)
	if !ok {
		return out, errors.New("webhook queue unavailable")
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var state string
		var enabled bool
		x := tx.QueryRow(ctx, `select d.state,e.enabled`+deliveryFrom+` where d.tenant_id=$1 and d.mode='sandbox' and d.id=$2`, p.TenantID, id).Scan(&state, &enabled)
		switch {
		case errors.Is(x, pgx.ErrNoRows):
			return ErrNotFound
		case x != nil:
			return x
		case state != "delivered" && state != "failed":
			return ErrDeliveryOpen
		case !enabled:
			return ErrEndpointOff
		}
		var made string
		if x = tx.QueryRow(ctx, `insert into cufs.webhook_deliveries(tenant_id,mode,endpoint_id,event_type,resource_id,payload,retry_of)
  select tenant_id,mode,endpoint_id,event_type,resource_id,payload,id from cufs.webhook_deliveries where tenant_id=$1 and mode='sandbox' and id=$2
  returning id::text`, p.TenantID, id).Scan(&made); x != nil {
			return x
		}
		if x = q.QueueWebhook(ctx, tx, p.TenantID, made); x != nil {
			return x
		}
		if out, x = scanDelivery(tx.QueryRow(ctx, "select "+deliveryColumns+deliveryFrom+" where d.tenant_id=$1 and d.mode='sandbox' and d.id=$2", p.TenantID, made)); x != nil {
			return x
		}
		return f.event(ctx, tx, p, "webhook_delivery.retried", made)
	})
	return
}
