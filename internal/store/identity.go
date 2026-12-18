package store

import (
	"context"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Directory struct{ Pool *pgxpool.Pool }

func (d Directory) Membership(ctx context.Context, iss, sub, tenant string) (identity.Principal, error) {
	p := identity.Principal{Issuer: iss, Subject: sub, TenantID: tenant}
	e := d.Pool.QueryRow(ctx, "select cufs.membership_role($1,$2,$3::uuid)", iss, sub, tenant).Scan(&p.Role)
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			return p, identity.ErrUnauthenticated
		}
		return p, errors.Join(identity.ErrUnavailable, e)
	}
	if p.Role == "" {
		return p, identity.ErrUnauthenticated
	}
	return p, nil
}
func (d Directory) LocalToken(ctx context.Context, hash, tenant string) (identity.Principal, error) {
	p := identity.Principal{TenantID: tenant, Issuer: "local"}
	e := d.Pool.QueryRow(ctx, "select subject, role from cufs.authenticate_local($1,$2::uuid)", hash, tenant).Scan(&p.Subject, &p.Role)
	if errors.Is(e, pgx.ErrNoRows) {
		return p, identity.ErrUnauthenticated
	}
	if e != nil {
		return p, errors.Join(identity.ErrUnavailable, e)
	}
	return p, nil
}
