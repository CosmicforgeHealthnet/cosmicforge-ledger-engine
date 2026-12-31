// Package testdb connects tests to the disposable database started by `make test-db`.
package testdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/jackc/pgx/v5"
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
func API(t testing.TB) *pgxpool.Pool    { t.Helper(); return open(t, "TEST_API_URL") }
func Worker(t testing.TB) *pgxpool.Pool { t.Helper(); return open(t, "TEST_WORKER_URL") }

// Migrator gives a test the same connections however often it asks. Helpers ask for each thing they make, and new ones each time used up the database.
func Migrator(t testing.TB) *pgxpool.Pool {
	t.Helper()
	if p, ok := migrators.Load(t); ok {
		return p.(*pgxpool.Pool)
	}
	p := open(t, "TEST_MIGRATOR_URL")
	migrators.Store(t, p)
	t.Cleanup(func() { migrators.Delete(t) })
	return p
}

var migrators sync.Map

// Financial builds the store exactly as the API process does.
func Financial(t testing.TB, api *pgxpool.Pool) store.Financial {
	t.Helper()
	p := publisher(t, api)
	return store.Financial{Pool: api, MainKey: Steps(), Publisher: p, Providers: provider.Connected(bankSecrets), QueueMessage: p.QueueMessage}
}

// bankSecrets are two for each test bank, as in the middle of a change of secrets.
func bankSecrets(code string) []string { return []string{code + " new secret", code + " old secret"} }

// Bank is a test bank that can sign messages.
func Bank(code string) provider.Simulator {
	return provider.Simulator{Code: code, Secrets: bankSecrets(code)}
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
	return store.Accounts{Pool: api, Announce: p.Announce, AnnounceSignUp: p.AnnounceSignUp, AnnounceCode: p.AnnounceCode, AnnounceInvitation: p.AnnounceInvitation, AnnounceTeam: p.AnnounceTeam, AnnounceMail: p.AnnounceMail, Queues: p, Steps: Steps()}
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

// Fund gives a merchant a payment without a fee that was confirmed ten days ago, so its money is available.
// Nobody is told about it.
func Fund(t testing.TB, migrator *pgxpool.Pool, tenant string, amount int64) (payment string) {
	t.Helper()
	ctx := context.Background()
	e := store.Scoped(ctx, migrator, tenant, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, `insert into cufs.ledger_accounts(tenant_id,mode,code,currency,normal_side)
   values($1,'sandbox','SIM_CLEARING','NGN','debit'),($1,'sandbox','SIM_MERCHANT_PAYABLE','NGN','credit') on conflict do nothing`, tenant); e != nil {
			return e
		}
		if e := tx.QueryRow(ctx, `insert into cufs.intents(tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,created_at,updated_at)
   values($1,'sandbox','payment',$2,'NGN',$3,'sandbox_confirmed','fund',now()-interval '10 days',now()-interval '10 days') returning id::text`, tenant, amount, "FUND-"+Key()).Scan(&payment); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, `insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,created_at)
   select $1,'sandbox',$2,d.id,c.id,$3,'NGN','sandbox_simulation',now()-interval '10 days' from cufs.ledger_accounts d cross join cufs.ledger_accounts c
   where d.tenant_id=$1 and c.tenant_id=$1 and d.code='SIM_CLEARING' and c.code='SIM_MERCHANT_PAYABLE'`, tenant, payment, amount)
		return e
	})
	if e != nil {
		t.Fatal(e)
	}
	return payment
}

// Executions builds the worker's side of refunds and transfers, with the worker's own database rights.
func Executions(t testing.TB) store.Executions {
	t.Helper()
	pool := Worker(t)
	return store.Executions{Pool: pool, Queue: publisher(t, pool).Queue}
}

// Execute carries out an approved refund or transfer as the worker does, with the simulated bank.
func Execute(t testing.TB, tenant, intent string) {
	t.Helper()
	ctx, x := context.Background(), Executions(t)
	taken, e := x.Begin(ctx, tenant, intent, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	answer, e := provider.Simulator{}.Execute(ctx, taken.Request)
	if e == nil {
		e = x.Finish(ctx, tenant, intent, answer)
	}
	if e != nil {
		t.Fatal(e)
	}
}

// Settle sends a settlement that was started as the worker does, with the simulated bank.
func Settle(t testing.TB, tenant, id string) {
	t.Helper()
	ctx, x := context.Background(), Executions(t)
	taken, e := x.BeginSettlement(ctx, tenant, id, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	answer, e := provider.Simulator{}.Execute(ctx, taken.Request)
	if e == nil {
		e = x.FinishSettlement(ctx, tenant, id, answer)
	}
	if e != nil {
		t.Fatal(e)
	}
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
