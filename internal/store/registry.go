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
	// Email is a customer's: the one the shop corrected, else from their latest checkout that has one. Null otherwise.
	Email *string `json:"email"`
}

// customerEmail is a customer's corrected email, else that of their latest checkout that has one, through the checkout's payment.
const customerEmail = `coalesce(x.email,(select c.customer_email from cufs.checkout_sessions c join cufs.intents i on (i.tenant_id,i.mode,i.id)=(c.tenant_id,c.mode,c.payment_id)
   where c.tenant_id=x.tenant_id and c.mode='sandbox' and i.customer_id=x.id and c.customer_email is not null order by c.created_at desc,c.id desc limit 1))`

// registries are the only names that may become part of a query. email is SQL over the row x.
var registries = map[string]struct{ table, name, link, email string }{
	"applications": {"cufs.applications", "name", "application_id", "null::text"},
	"customers":    {"cufs.customers", "reference", "customer_id", customerEmail},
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
	// The search finds the reference, or for a customer, the email it shows.
	match := fmt.Sprintf("strpos(lower(x.%s),lower($2))>0", r.name)
	if kind == "customers" {
		match = "(" + match + " or strpos(lower(coalesce(" + customerEmail + ",'')),lower($2))>0)"
	}
	from := fmt.Sprintf(" from %s x where x.tenant_id=$1 and x.mode='sandbox' and %s", r.table, match)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*)"+from, p.TenantID, query).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, fmt.Sprintf(`select y.id::text,y.name,y.created_at,s.last,coalesce(s.paid,0)::int,coalesce(s.collected,0)::text,
   (select coalesce(sum(i.amount_minor),0)::text from cufs.intents i join cufs.intents o on (o.tenant_id,o.mode,o.id)=(i.tenant_id,i.mode,i.payment_id)
    where i.tenant_id=$1 and i.mode='sandbox' and i.state='succeeded' and o.%[1]s=y.id),y.email
   from (select x.id,x.%[2]s as name,x.created_at,%[4]s as email%[3]s) y
   left join (select %[1]s as id,max(created_at) as last,count(*) filter (where state='sandbox_confirmed') as paid,sum(amount_minor) filter (where state='sandbox_confirmed') as collected
    from cufs.intents where tenant_id=$1 and mode='sandbox' and %[1]s is not null group by 1) s on s.id=y.id
   order by coalesce(s.last,y.created_at) desc,y.id desc limit $3 offset $4`, r.link, r.name, from, r.email), p.TenantID, query, limit, offset)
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
