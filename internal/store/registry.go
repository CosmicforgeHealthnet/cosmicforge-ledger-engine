package store

import (
	"context"
	"fmt"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// RegistryRecord is an application or a customer code, with what its payments add up to.
type RegistryRecord struct {
	ID           string     `json:"id"`
	Value        string     `json:"value"`
	CreatedAt    time.Time  `json:"created_at"`
	LastActivity *time.Time `json:"last_activity"` // the newest payment, whatever came of it
	Paid         int        `json:"paid_count"`
	Collected    string     `json:"collected_minor"`
	Refunded     string     `json:"refunded_minor"`
}

// registries are the only names that may become part of a query.
var registries = map[string]struct{ table, name, link string }{
	"applications": {"cufs.applications", "name", "application_id"},
	"customers":    {"cufs.customers", "reference", "customer_id"},
}

// RegistryList gives one page, the most recently used first, and how many match in total.
func (f Financial) RegistryList(ctx context.Context, p identity.Principal, kind, query string, limit, offset int) (out []RegistryRecord, total int, e error) {
	out = []RegistryRecord{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	r, ok := registries[kind]
	if !ok {
		return out, 0, ErrNotFound
	}
	from := fmt.Sprintf(" from %s x where x.tenant_id=$1 and x.mode='sandbox' and strpos(lower(x.%s),lower($2))>0", r.table, r.name)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*)"+from, p.TenantID, query).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, fmt.Sprintf(`select y.id::text,y.name,y.created_at,s.last,coalesce(s.paid,0)::int,coalesce(s.collected,0)::text,
   (select coalesce(sum(i.amount_minor),0)::text from cufs.intents i join cufs.intents o on (o.tenant_id,o.mode,o.id)=(i.tenant_id,i.mode,i.payment_id)
    where i.tenant_id=$1 and i.mode='sandbox' and i.state='approved' and o.%[1]s=y.id)
   from (select x.id,x.%[2]s as name,x.created_at%[3]s) y
   left join (select %[1]s as id,max(created_at) as last,count(*) filter (where state='sandbox_confirmed') as paid,sum(amount_minor) filter (where state='sandbox_confirmed') as collected
    from cufs.intents where tenant_id=$1 and mode='sandbox' and %[1]s is not null group by 1) s on s.id=y.id
   order by coalesce(s.last,y.created_at) desc,y.id desc limit $3 offset $4`, r.link, r.name, from), p.TenantID, query, limit, offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows(out, rows, pgx.RowToStructByPos[RegistryRecord])
		return e
	})
	return
}
func (f Financial) RegistryCreate(ctx context.Context, p identity.Principal, kind, value string) (out RegistryRecord, e error) {
	if !p.Allows("manage") && (kind != "customers" || !p.Allows("add_customer")) {
		return out, ErrForbidden
	}
	r, ok := registries[kind]
	if !ok {
		return out, ErrNotFound
	}
	q := fmt.Sprintf("insert into %s(tenant_id,mode,%s) values($1,'sandbox',$2) returning id::text,%[2]s,created_at", r.table, r.name)
	out.Collected, out.Refunded = "0", "0"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx, q, p.TenantID, value).Scan(&out.ID, &out.Value, &out.CreatedAt)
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
