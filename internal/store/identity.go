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
	p := identity.Principal{TenantID: tenant, Issuer: "local", Verified: true}
	e := d.Pool.QueryRow(ctx, "select subject, role from cufs.authenticate_local($1,$2::uuid)", hash, tenant).Scan(&p.Subject, &p.Role)
	if errors.Is(e, pgx.ErrNoRows) {
		return p, identity.ErrUnauthenticated
	}
	if e != nil {
		return p, errors.Join(identity.ErrUnavailable, e)
	}
	return p, nil
}
func (d Directory) MerchantsOf(ctx context.Context, iss, sub string) ([]identity.Merchant, error) {
	rows, e := d.Pool.Query(ctx, "select tenant_id::text,name,role from cufs.merchants_of($1,$2)", iss, sub)
	if e != nil {
		return nil, errors.Join(identity.ErrUnavailable, e)
	}
	out, e := pgx.CollectRows(rows, pgx.RowToStructByPos[identity.Merchant])
	if e != nil {
		return nil, errors.Join(identity.ErrUnavailable, e)
	}
	if out == nil {
		out = []identity.Merchant{}
	}
	return out, nil
}
func (d Directory) LocalMerchants(ctx context.Context, hash string) (identity.Principal, []identity.Merchant, error) {
	p := identity.Principal{Issuer: "local"}
	var m identity.Merchant
	e := d.Pool.QueryRow(ctx, "select tenant_id::text,name,subject,role from cufs.local_merchant($1)", hash).Scan(&m.ID, &m.Name, &p.Subject, &m.Role)
	if errors.Is(e, pgx.ErrNoRows) {
		return p, nil, identity.ErrUnauthenticated
	}
	if e != nil {
		return p, nil, errors.Join(identity.ErrUnavailable, e)
	}
	return p, []identity.Merchant{m}, nil
}
