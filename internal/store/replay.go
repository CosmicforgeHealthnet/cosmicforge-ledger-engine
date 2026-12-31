package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/events"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrTooManyEvents means that a shop asked for more webhooks at once than we send again in one go.
var ErrTooManyEvents = errors.New("too many events for one replay")

// Queues puts work back into the worker's queues, in the caller's transaction. The job publisher is one.
type Queues interface {
	Queue(ctx context.Context, tx pgx.Tx, ev events.Event) error
	// QueueMessageAgain queues a provider's message that was looked at before; again counts how often.
	QueueMessageAgain(ctx context.Context, tx pgx.Tx, id string, again int) error
}

// RecordEvent is an event of one record. Sequence is its place among the record's events.
type RecordEvent struct {
	ID         string     `json:"id"`
	Type       string     `json:"type"`
	Sequence   int64      `json:"sequence"`
	HappenedAt time.Time  `json:"happened_at"`
	HandledAt  *time.Time `json:"handled_at"`
	Webhooks   int        `json:"webhooks"`
}

const recordEventColumns = "select id::text,event_type,sequence,happened_at,handled_at,webhooks from "

func (a Accounts) StaffRecordEvents(ctx context.Context, session, shop, record string) ([]RecordEvent, error) {
	return staffRows[RecordEvent](ctx, a, recordEventColumns+"cufs.staff_record_events($1,$2,$3)", Digest(session), shop, record)
}

// replay queues what the query gives: the events of one record, in their order.
func replay(ctx context.Context, tx pgx.Tx, q Queues, shop, record, sql string, args ...any) (int, error) {
	if q == nil {
		return 0, errors.New("event queue unavailable")
	}
	rows, e := tx.Query(ctx, sql, args...)
	if e != nil {
		return 0, e
	}
	all, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (events.Event, error) {
		ev := events.Event{TenantID: shop, Mode: "sandbox", AggregateID: record}
		return ev, row.Scan(&ev.ID, &ev.Type, &ev.Version)
	})
	if e != nil {
		return 0, e
	}
	for _, ev := range all {
		if e = q.Queue(ctx, tx, ev); e != nil {
			return 0, e
		}
	}
	return len(all), nil
}

// StaffReplay lets the worker handle the events of one record again. Whatever was done already is not done twice.
func (a Accounts) StaffReplay(ctx context.Context, session, shop, record, reason string) (n int, e error) {
	if !shortText(reason, 500) {
		return 0, ErrInvalid
	}
	e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) (e error) {
		n, e = replay(ctx, tx, a.Queues, shop, record, "select id::text,event_type,version from cufs.staff_replay($1,$2,$3,$4)", Digest(session), shop, record, reason)
		return
	})
	return n, staffError(e)
}

// retryMessage opens a message that was set aside, and queues it when it is about a request. Money that came in is looked for by itself.
func retryMessage(ctx context.Context, tx pgx.Tx, q Queues, id, sql string, args ...any) error {
	var kind string
	var again int
	if e := tx.QueryRow(ctx, sql, args...).Scan(&kind, &again); e != nil || kind != provider.AboutRequest {
		return e
	}
	if q == nil {
		return errors.New("message queue unavailable")
	}
	return q.QueueMessageAgain(ctx, tx, id, again)
}
func (a Accounts) StaffRetryMessage(ctx context.Context, session, id, reason string) error {
	if !shortText(reason, 400) {
		return ErrInvalid
	}
	return staffError(pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		return retryMessage(ctx, tx, a.Queues, id, "select kind,again from cufs.staff_retry_message($1,$2,$3)", Digest(session), id, reason)
	}))
}

// UnhandledEvent is an event that the worker did not handle in time.
type UnhandledEvent struct {
	MerchantID string    `json:"merchant_id"`
	RecordID   string    `json:"record_id"`
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Sequence   int64     `json:"sequence"`
	HappenedAt time.Time `json:"happened_at"`
}

// Events lists the events of one record, for the operator command.
func (m Merchants) Events(ctx context.Context, shop, record string) ([]RecordEvent, error) {
	if !financial.ValidID(shop) || !financial.ValidID(record) {
		return nil, errors.New("give the ID of the merchant and of the record")
	}
	rows, e := m.Pool.Query(ctx, recordEventColumns+"cufs.record_events($1,$2)", shop, record)
	if e != nil {
		return nil, failed("read the events", e)
	}
	return pgx.AppendRows([]RecordEvent{}, rows, pgx.RowToStructByPos[RecordEvent])
}

// Unhandled lists events that wait for more than ten minutes, up to a hundred of each shop.
func (m Merchants) Unhandled(ctx context.Context) ([]UnhandledEvent, error) {
	rows, e := m.Pool.Query(ctx, "select shop_id::text,record_id::text,id::text,event_type,sequence,happened_at from cufs.unhandled_events('10 minutes')")
	if e != nil {
		return nil, failed("read the events", e)
	}
	return pgx.AppendRows([]UnhandledEvent{}, rows, pgx.RowToStructByPos[UnhandledEvent])
}

func operatorError(e error) error {
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF024":
			return errors.New("there is nothing with that ID")
		case "CF023":
			return errors.New("only a message that was set aside can be looked at again, at most 20 times")
		}
	}
	return failed("handle it again", e)
}

// Replay is StaffReplay for the operator command.
func (m Merchants) Replay(ctx context.Context, q Queues, shop, record, reason string) (n int, e error) {
	if !financial.ValidID(shop) || !financial.ValidID(record) || !shortText(reason, 500) {
		return 0, errors.New("give the ID of the merchant and of the record, and a reason of up to 500 characters")
	}
	if e = pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) (e error) {
		n, e = replay(ctx, tx, q, shop, record, "select id::text,event_type,version from cufs.replay_events(null,$1,$2,$3)", shop, record, reason)
		return
	}); e != nil {
		return 0, operatorError(e)
	}
	return n, nil
}

// RetryMessage is StaffRetryMessage for the operator command.
func (m Merchants) RetryMessage(ctx context.Context, q Queues, id, reason string) error {
	if !financial.ValidID(id) || !shortText(reason, 400) {
		return errors.New("give the ID of the message, and a reason of up to 400 characters")
	}
	if e := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		return retryMessage(ctx, tx, q, id, "select kind,again from cufs.retry_message(null,$1,$2)", id, reason)
	}); e != nil {
		return operatorError(e)
	}
	return nil
}

// WebhookReplay says which events an endpoint gets once more: those of a time, or those of one record.
type WebhookReplay struct {
	From   *time.Time `json:"from"`
	To     *time.Time `json:"to"`
	Record *string    `json:"resource_id"`
}

// Validate accepts a time of up to 31 days, or one record.
func (r WebhookReplay) Validate() error {
	if r.Record != nil {
		if r.From != nil || r.To != nil || !financial.ValidID(*r.Record) {
			return ErrInvalid
		}
		return nil
	}
	if r.From == nil || r.To == nil || !r.From.Before(*r.To) || r.To.Sub(*r.From) > 31*24*time.Hour {
		return ErrInvalid
	}
	return nil
}

// ReplayWebhooks sends events once more to one endpoint, also those that it missed. It only tells the shop's server: no money moves.
func (f Financial) ReplayWebhooks(ctx context.Context, p identity.Principal, id string, in WebhookReplay) (n int, e error) {
	if !p.Allows("manage") {
		return 0, ErrForbidden
	}
	if e = in.Validate(); e != nil {
		return 0, e
	}
	q, ok := f.Publisher.(WebhookQueue)
	if !ok {
		return 0, errors.New("webhook queue unavailable")
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "select d::text from cufs.replay_webhooks($1,$2,$3,$4,$5) d", p.TenantID, id, in.From, in.To, in.Record)
		if e != nil {
			return e
		}
		all, e := pgx.CollectRows(rows, pgx.RowTo[string])
		if e != nil {
			return e
		}
		for _, d := range all {
			if e = q.QueueWebhook(ctx, tx, p.TenantID, d); e != nil {
				return e
			}
		}
		n = len(all)
		return f.event(ctx, tx, p, "webhook_endpoint.replayed", id)
	})
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF023":
			e = ErrEndpointOff
		case "CF024":
			e = ErrNotFound
		case "CF029":
			e = ErrTooManyEvents
		}
	}
	if e != nil {
		return 0, e
	}
	return n, nil
}
