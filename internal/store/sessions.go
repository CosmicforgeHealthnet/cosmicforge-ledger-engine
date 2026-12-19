package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// OpenSession is a place where a person is, or recently was, signed in.
type OpenSession struct {
	Browser string    `json:"browser"`
	SeenAt  time.Time `json:"seen_at"`
	Status  string    `json:"status"` // current, active or ended
}

// NameSession remembers which browser opened a session, so its owner can recognise it.
func (a Accounts) NameSession(ctx context.Context, token, browser string) error {
	_, e := a.Pool.Exec(ctx, "select cufs.name_session($1,$2)", Digest(token), browser)
	return e
}

// Sessions gives this person's newest sessions, the one that asks first.
func (a Accounts) Sessions(ctx context.Context, token string) ([]OpenSession, error) {
	rows, e := a.Pool.Query(ctx, "select browser,seen_at,status from cufs.my_sessions($1)", Digest(token))
	if e != nil {
		return nil, e
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[OpenSession])
}

// CloseOtherSessions signs this person out everywhere else, and tells in how many places.
func (a Accounts) CloseOtherSessions(ctx context.Context, token string) (n int, e error) {
	e = a.Pool.QueryRow(ctx, "select cufs.close_other_sessions($1)", Digest(token)).Scan(&n)
	return n, e
}
