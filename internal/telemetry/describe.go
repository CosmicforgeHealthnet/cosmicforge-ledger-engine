package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// SafeError is a fixed, developer-written reason that is always safe to log.
// Never build one from request data, tokens, URLs or upstream responses.
type SafeError string

func (e SafeError) Error() string { return string(e) }

// Describe classifies an error for logs. Raw error text is deliberately omitted:
// PostgreSQL and driver messages can contain submitted values, hosts and identities.
func Describe(e error) string {
	if e == nil {
		return "none"
	}
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		parts := []string{"postgres sqlstate=" + pg.Code}
		if pg.TableName != "" {
			parts = append(parts, "table="+pg.TableName)
		}
		if pg.ConstraintName != "" {
			parts = append(parts, "constraint="+pg.ConstraintName)
		}
		if pg.Routine != "" {
			parts = append(parts, "routine="+pg.Routine)
		}
		return strings.Join(parts, " ")
	}
	var safe SafeError
	var op *net.OpError
	var dns *net.DNSError
	var netErr net.Error
	var connect *pgconn.ConnectError
	switch {
	case errors.As(e, &safe):
		return string(safe)
	case errors.Is(e, context.Canceled):
		return "canceled"
	case errors.Is(e, context.DeadlineExceeded):
		return "timeout"
	case errors.As(e, &dns):
		return "dns lookup failed"
	case errors.As(e, &netErr) && netErr.Timeout():
		return "network timeout"
	case errors.As(e, &op):
		return "network " + op.Op + " failed"
	case errors.As(e, &connect):
		return "postgres connection failed"
	}
	return fmt.Sprintf("type=%T", innermost(e))
}

func innermost(e error) error {
	for {
		switch x := e.(type) {
		case interface{ Unwrap() error }:
			next := x.Unwrap()
			if next == nil {
				return e
			}
			e = next
		case interface{ Unwrap() []error }:
			all := x.Unwrap()
			if len(all) == 0 {
				return e
			}
			e = all[len(all)-1]
		default:
			return e
		}
	}
}
