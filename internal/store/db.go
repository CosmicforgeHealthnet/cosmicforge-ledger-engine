package store

import (
	"context"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"time"
)

func Connect(ctx context.Context, c config.Config) (*pgxpool.Pool, error) {
	pc, e := pgxpool.ParseConfig(c.DatabaseURL)
	if e != nil {
		return nil, errors.New("invalid database configuration")
	}
	pc.MaxConns = c.PoolSize
	pc.MinConns = 1
	pc.MaxConnLifetime = 30 * time.Minute
	pc.MaxConnIdleTime = 5 * time.Minute
	pc.ConnConfig.ConnectTimeout = 5 * time.Second
	pc.ConnConfig.RuntimeParams["application_name"] = "cufs-" + c.Environment
	pc.ConnConfig.RuntimeParams["statement_timeout"] = "10000"
	pc.ConnConfig.RuntimeParams["lock_timeout"] = "3000"
	pc.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "15000"
	p, e := pgxpool.NewWithConfig(ctx, pc)
	if e != nil {
		return nil, errors.New("database initialization failed")
	}
	if e = p.Ping(ctx); e != nil {
		p.Close()
		return nil, errors.New("database unavailable")
	}
	return p, nil
}
func Scope(ctx context.Context, tx pgx.Tx, tenant string) error {
	_, e := tx.Exec(ctx, "select set_config('cufs.tenant_id',$1,true),set_config('cufs.mode','sandbox',true)", tenant)
	return e
}

// In a pooled connection, scope must be transaction-local, never SET session-wide.
func Scoped(ctx context.Context, p *pgxpool.Pool, tenant string, fn func(pgx.Tx) error) error {
	tx, e := p.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(context.Background())
	if e = Scope(ctx, tx, tenant); e != nil {
		return e
	}
	if e = fn(tx); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func CheckRuntime(ctx context.Context, p *pgxpool.Pool, expected, environment string) error {
	var user, dbEnvironment string
	var elevated bool
	var version int
	e := p.QueryRow(ctx, `select current_user, rolsuper or rolbypassrls or rolcreaterole or rolcreatedb from pg_roles where rolname=current_user`).Scan(&user, &elevated)
	if e != nil || user != expected || elevated {
		return errors.New("runtime database role must be restricted and role-specific")
	}
	if e = p.QueryRow(ctx, "select coalesce(max(version),0) from cufs.schema_migrations").Scan(&version); e != nil || version != 2 {
		return errors.New("database migrations are missing or incompatible")
	}
	if e = p.QueryRow(ctx, "select environment from cufs.database_environment where singleton=true").Scan(&dbEnvironment); e != nil || dbEnvironment != environment {
		return errors.New("database deployment environment mismatch")
	}
	return nil
}
