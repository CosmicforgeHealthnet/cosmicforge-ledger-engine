package store

import (
	"context"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

type RegistryRecord struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

func (f Financial) RegistryList(ctx context.Context, p identity.Principal, kind string, limit, offset int) (out []RegistryRecord, e error) {
	out = []RegistryRecord{}
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	var q string
	switch kind {
	case "applications":
		q = "select id::text,name from cufs.applications where tenant_id=$1 and mode='sandbox' order by created_at desc,id desc limit $2 offset $3"
	case "customers":
		q = "select id::text,reference from cufs.customers where tenant_id=$1 and mode='sandbox' order by created_at desc,id desc limit $2 offset $3"
	default:
		return out, ErrNotFound
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, q, p.TenantID, limit, offset)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var x RegistryRecord
			if e = rows.Scan(&x.ID, &x.Value); e != nil {
				return e
			}
			out = append(out, x)
		}
		return rows.Err()
	})
	return
}
func (f Financial) RegistryCreate(ctx context.Context, p identity.Principal, kind, value string) (out RegistryRecord, e error) {
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	var q string
	switch kind {
	case "applications":
		q = "insert into cufs.applications(tenant_id,mode,name) values($1,'sandbox',$2) returning id::text,name"
	case "customers":
		q = "insert into cufs.customers(tenant_id,mode,reference) values($1,'sandbox',$2) returning id::text,reference"
	default:
		return out, ErrNotFound
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx, q, p.TenantID, value).Scan(&out.ID, &out.Value)
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		return f.event(ctx, tx, p, kind+".created", out.ID)
	})
	return
}
