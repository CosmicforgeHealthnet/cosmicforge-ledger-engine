package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// IntentFilter narrows a list of records. Empty fields do not filter. The API has checked every value.
type IntentFilter struct {
	Kind, State, Channel, Application, Customer string
	Query                                       string // part of a reference or customer code, or the start of a record number
	Size                                        string // "full" or "partial" refunds
	From, To                                    string // days in Lagos, both included
	Min, Max                                    int64  // kobo, both included
	Recipient                                   string // payouts to this recipient
	Reference                                   string // checkout sessions with exactly this reference
	Payouts                                     bool   // only transfers to a recipient
	Limit, Offset                               int
}

const lagosDay = "(intents.created_at at time zone 'Africa/Lagos')::date"

// where gives the conditions and their values. Values are always parameters, never part of the text.
func (f IntentFilter) where(tenant string) (string, []any) {
	parts, args := []string{"intents.tenant_id=$1", "intents.mode='sandbox'"}, []any{tenant}
	add := func(condition string, value any) {
		args = append(args, value)
		parts = append(parts, strings.ReplaceAll(condition, "?", fmt.Sprintf("$%d", len(args))))
	}
	for _, x := range []struct{ condition, value string }{
		{"intents.kind=?", f.Kind}, {"intents.state=?", f.State}, {"intents.channel=?", f.Channel},
		{"intents.customer_id=?::uuid", f.Customer},
		{"intents.recipient_id=?::uuid", f.Recipient},
		// A refund belongs to the application that took its payment.
		{"coalesce(intents.application_id,(select p.application_id from cufs.intents p where (p.tenant_id,p.mode,p.id)=(intents.tenant_id,intents.mode,intents.payment_id)))=?::uuid", f.Application},
		{lagosDay + ">=?::date", f.From}, {lagosDay + "<=?::date", f.To},
	} {
		if x.value != "" {
			add(x.condition, x.value)
		}
	}
	if f.Payouts {
		parts = append(parts, "intents.kind='transfer'", "intents.recipient_id is not null")
	}
	if f.Min > 0 {
		add("intents.amount_minor>=?", f.Min)
	}
	if f.Max > 0 {
		add("intents.amount_minor<=?", f.Max)
	}
	if f.Size != "" {
		add("(intents.amount_minor=(select p.amount_minor from cufs.intents p where (p.tenant_id,p.mode,p.id)=(intents.tenant_id,intents.mode,intents.payment_id)))=?", f.Size == "full")
	}
	if f.Query != "" {
		query := strings.ToLower(f.Query)
		add(`(strpos(lower(intents.reference),?)>0 or exists(select 1 from cufs.customers c
   where (c.tenant_id,c.mode,c.id)=(intents.tenant_id,intents.mode,intents.customer_id) and strpos(lower(c.reference),?)>0)
   or strpos(lower(`+intentEmail+`),?)>0)`, query)
		// People search for what they see: PAY-1A2B3C4D is the start of the record's id.
		number := query
		for _, prefix := range []string{"pay-", "rfd-", "trf-"} {
			number = strings.TrimPrefix(number, prefix)
		}
		if number != "" {
			last := parts[len(parts)-1]
			parts = parts[:len(parts)-1]
			add("("+last+" or starts_with(intents.id::text,?) or starts_with(intents.payment_id::text,?))", number)
		}
	}
	return strings.Join(parts, " and "), args
}

// List gives one page, newest first, and how many records match in total.
func (f Financial) List(ctx context.Context, p identity.Principal, filter IntentFilter) (out []Intent, total int, e error) {
	out = []Intent{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	where, args := filter.where(p.TenantID)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.intents where "+where, args...).Scan(&total); e != nil {
			return e
		}
		n := len(args)
		rows, e := tx.Query(ctx, fmt.Sprintf("select %s from cufs.intents where %s order by intents.created_at desc,intents.id desc limit $%d offset $%d", columns, where, n+1, n+2),
			append(args, filter.Limit, filter.Offset)...)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			i, e := scan(rows)
			if e != nil {
				return e
			}
			out = append(out, i)
		}
		return rows.Err()
	})
	return
}

type ChannelTotal struct {
	Channel string `json:"channel"`
	Amount  string `json:"amount_minor"`
}
type DayTotal struct {
	Day     string `json:"day"`
	Gross   string `json:"gross_minor"`
	Refunds string `json:"refunds_minor"`
	Fees    string `json:"fees_minor"`
}

// Summary describes the records created in a period. Amounts are text, because sums can pass what browsers count exactly.
type Summary struct {
	Confirmed        int            `json:"confirmed"`
	Processing       int            `json:"processing"`
	Failed           int            `json:"failed"`
	Gross            string         `json:"gross_minor"`
	Refunds          string         `json:"refunds_minor"`
	Fees             string         `json:"fees_minor"`
	RefundCount      int            `json:"refund_count"`
	PendingRefunds   int            `json:"pending_refunds"`
	PendingTransfers int            `json:"pending_transfers"`
	Channels         []ChannelTotal `json:"channels"`
	Days             []DayTotal     `json:"days"`
}

// Summary needs a filter with From and To. Only approved refunds count, although none is paid out in the sandbox.
func (f Financial) Summary(ctx context.Context, p identity.Principal, filter IntentFilter) (out Summary, e error) {
	out = Summary{Channels: []ChannelTotal{}, Days: []DayTotal{}}
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	where, args := filter.where(p.TenantID)
	n := len(args)
	const paid, refunded = "filter (where kind='payment' and state='sandbox_confirmed')", "filter (where kind='refund' and state='approved')"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, `select count(*) `+paid+`,count(*) filter (where state='created'),count(*) filter (where state='sandbox_failed'),
   coalesce(sum(amount_minor) `+paid+`,0)::text,coalesce(sum(amount_minor) `+refunded+`,0)::text,coalesce(sum(fee_minor) `+paid+`,0)::text,count(*) `+refunded+`,
   count(*) filter (where kind='refund' and state='approval_pending'),count(*) filter (where kind='transfer' and state='approval_pending')
   from cufs.intents where `+where, args...).Scan(&out.Confirmed, &out.Processing, &out.Failed, &out.Gross, &out.Refunds, &out.Fees, &out.RefundCount, &out.PendingRefunds, &out.PendingTransfers); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, `select coalesce(channel,''),sum(amount_minor)::text from cufs.intents where `+where+` and kind='payment' and state='sandbox_confirmed'
   group by 1 order by sum(amount_minor) desc`, args...)
		if e != nil {
			return e
		}
		if out.Channels, e = pgx.AppendRows(out.Channels, rows, pgx.RowToStructByPos[ChannelTotal]); e != nil {
			return e
		}
		// Every day of the period, also those without records.
		rows, e = tx.Query(ctx, fmt.Sprintf(`select d::date::text,coalesce(x.gross,0)::text,coalesce(x.refunds,0)::text,coalesce(x.fees,0)::text from generate_series($%d::date,$%d::date,interval '1 day') d
   left join (select %s as day,sum(amount_minor) %s as gross,sum(amount_minor) %s as refunds,sum(fee_minor) %s as fees from cufs.intents where %s group by 1) x on x.day=d::date order by d`,
			n+1, n+2, lagosDay, paid, refunded, paid, where), append(args, filter.From, filter.To)...)
		if e != nil {
			return e
		}
		out.Days, e = pgx.AppendRows(out.Days, rows, pgx.RowToStructByPos[DayTotal])
		return e
	})
	return
}
