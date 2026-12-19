// Package testdb connects tests to the disposable database started by `make test-db`.
package testdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"testing"

	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var Roles = []string{"owner", "maker", "checker", "developer", "auditor", "sandbox_operator"}

// Env returns a test setting, skipping the test when the database suite is not running.
func Env(t testing.TB, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s is not set; run make test-db", name)
	}
	return v
}

func open(t testing.TB, name string) *pgxpool.Pool {
	t.Helper()
	p, e := store.Connect(context.Background(), config.Config{DatabaseURL: Env(t, name), Environment: "local", PoolSize: 12})
	if e != nil {
		t.Fatalf("%s: %v", name, e)
	}
	t.Cleanup(p.Close)
	return p
}

// API, Worker and Migrator connect with the real, separately privileged database roles.
func API(t testing.TB) *pgxpool.Pool      { t.Helper(); return open(t, "TEST_API_URL") }
func Worker(t testing.TB) *pgxpool.Pool   { t.Helper(); return open(t, "TEST_WORKER_URL") }
func Migrator(t testing.TB) *pgxpool.Pool { t.Helper(); return open(t, "TEST_MIGRATOR_URL") }

// Financial builds the store exactly as the API process does.
func Financial(t testing.TB, api *pgxpool.Pool) store.Financial {
	t.Helper()
	return store.Financial{Pool: api, Publisher: publisher(t, api)}
}
func publisher(t testing.TB, api *pgxpool.Pool) jobs.Publisher {
	t.Helper()
	client, e := jobs.Inserter(api)
	if e != nil {
		t.Fatal(e)
	}
	return jobs.Publisher{Client: client}
}

// Accounts builds the sign-in store exactly as the API process does.
func Accounts(t testing.TB, api *pgxpool.Pool) store.Accounts {
	t.Helper()
	p := publisher(t, api)
	return store.Accounts{Pool: api, Announce: p.Announce, AnnounceSignUp: p.AnnounceSignUp, AnnounceCode: p.AnnounceCode, AnnounceInvitation: p.AnnounceInvitation, AnnounceTeam: p.AnnounceTeam, Steps: Steps()}
}

// Steps is the key of the second step in tests.
func Steps() secondstep.Key {
	k, e := secondstep.New("a key that is only for the tests")
	if e != nil {
		panic(e)
	}
	return k
}

// Tenant is a fresh merchant with one member and one local token per role.
type Tenant struct {
	ID     string
	Tokens map[string]string
}

func (x Tenant) As(role string) identity.Principal {
	return identity.Principal{Issuer: "local", Subject: role, Role: role, TenantID: x.ID}
}

func NewTenant(t testing.TB, migrator *pgxpool.Pool) Tenant {
	t.Helper()
	ctx := context.Background()
	x := Tenant{Tokens: map[string]string{}}
	if e := migrator.QueryRow(ctx, "insert into cufs.tenants(name) values('Test merchant') returning id::text").Scan(&x.ID); e != nil {
		t.Fatal(e)
	}
	for _, role := range Roles {
		x.Tokens[role] = "cf_local_" + rand.Text() + rand.Text()
		if _, e := migrator.Exec(ctx, "insert into cufs.memberships(tenant_id,issuer,subject,role) values($1,'local',$2,$2)", x.ID, role); e != nil {
			t.Fatal(e)
		}
		if _, e := migrator.Exec(ctx, "insert into cufs.local_tokens(token_hash,tenant_id,subject,expires_at) values($1,$2,$3,now()+interval '1 hour')", Hash(x.Tokens[role]), x.ID, role); e != nil {
			t.Fatal(e)
		}
	}
	return x
}

func Hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Key returns a unique value valid as an idempotency key or reference.
func Key() string { return rand.Text() }

// Code returns the SQLSTATE of a PostgreSQL error, or an empty string.
func Code(e error) string {
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		return pg.Code
	}
	return ""
}
