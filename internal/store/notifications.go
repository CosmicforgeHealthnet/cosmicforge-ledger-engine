package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Topics a person can receive by email or not. Security emails are always sent.
var Topics = []string{"approvals", "decisions", "payments", "team"}

type Notification struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"merchant_id"`
	Topic      string    `json:"topic"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	Link       string    `json:"link"`
	CreatedAt  time.Time `json:"created_at"`
	Read       bool      `json:"read"`
}
type Setting struct {
	Topic string `json:"topic"`
	Email bool   `json:"email"`
}

// Peek tells whose session this is without keeping it open. Returns the account's ID.
func (a Accounts) Peek(ctx context.Context, token string) (string, error) {
	var id, email string
	e := a.Pool.QueryRow(ctx, "select id::text,email from cufs.session_peek($1)", Digest(token)).Scan(&id, &email)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", identity.ErrUnauthenticated
	}
	if e != nil {
		return "", errors.Join(identity.ErrUnavailable, e)
	}
	return id, nil
}

// Touch is Peek for something the person did, which keeps the session open.
func (a Accounts) Touch(ctx context.Context, token string) (string, error) {
	id, _, e := a.session(ctx, token)
	return id, e
}

// Notifications returns a page of them, newest first, and how many are unread, counted up to 100.
func (a Accounts) Notifications(ctx context.Context, id string, limit, offset int) (out []Notification, unread int, e error) {
	rows, e := a.Pool.Query(ctx, "select id::text,merchant_id,topic,title,body,link,created_at,read from cufs.my_notifications($1,$2,$3)", id, limit, offset)
	if e != nil {
		return nil, 0, e
	}
	if out, e = pgx.CollectRows(rows, pgx.RowToStructByPos[Notification]); e != nil {
		return nil, 0, e
	}
	if out == nil {
		out = []Notification{}
	}
	e = a.Pool.QueryRow(ctx, "select cufs.my_unread($1)", id).Scan(&unread)
	return out, unread, e
}

// MarkRead marks one notification as read, or with all also every older one.
func (a Accounts) MarkRead(ctx context.Context, id, notification string, all bool) error {
	var found bool
	if e := a.Pool.QueryRow(ctx, "select cufs.mark_read($1,$2,$3)", id, notification, all).Scan(&found); e != nil {
		return e
	}
	if !found {
		return ErrNotFound
	}
	return nil
}
func (a Accounts) Settings(ctx context.Context, id string) ([]Setting, error) {
	rows, e := a.Pool.Query(ctx, "select topic,email from cufs.my_settings($1)", id)
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Setting])
}
func (a Accounts) Set(ctx context.Context, id string, s Setting) error {
	if !slices.Contains(Topics, s.Topic) {
		return ErrNotFound
	}
	_, e := a.Pool.Exec(ctx, "select cufs.set_setting($1,$2,$3)", id, s.Topic, s.Email)
	return e
}
