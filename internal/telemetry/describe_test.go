package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestDescribe(t *testing.T) {
	pg := &pgconn.PgError{Code: "23505", Message: "SECRET-message", Detail: "Key (reference)=(SECRET-value)", TableName: "customers", ConstraintName: "customers_key"}
	cases := []struct {
		err  error
		want string
	}{
		{nil, "none"},
		{fmt.Errorf("SECRET: %w", pg), "postgres sqlstate=23505 table=customers constraint=customers_key"},
		{errors.Join(errors.New("SECRET"), pg), "postgres sqlstate=23505 table=customers constraint=customers_key"},
		{errors.Join(errors.New("SECRET"), SafeError("introspection rejected")), "introspection rejected"},
		{fmt.Errorf("SECRET: %w", context.DeadlineExceeded), "timeout"},
		{context.Canceled, "canceled"},
		{&net.OpError{Op: "dial", Err: errors.New("SECRET-host")}, "network dial failed"},
		{errors.New("SECRET"), "type=*errors.errorString"},
	}
	for _, c := range cases {
		got := Describe(c.err)
		if got != c.want || strings.Contains(got, "SECRET") {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}
