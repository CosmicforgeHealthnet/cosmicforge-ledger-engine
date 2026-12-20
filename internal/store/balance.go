package store

import (
	"context"
	"strconv"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Balance says where the money of a merchant is. Total = available + pending + held. Amounts are text,
// because sums can pass what browsers count exactly. Available is below zero when more is asked for than there is.
type Balance struct {
	Currency     string `json:"currency"`
	Mode         string `json:"mode"`
	PayableMinor string `json:"simulated_payable_minor"` // all confirmed payments, after fees
	Available    string `json:"available_minor"`
	Pending      string `json:"pending_minor"` // confirmed, but usable from the next working day
	Held         string `json:"held_minor"`    // refunds and transfers that wait for approval or are not sent yet
	// The next day on which pending money becomes available, and how much. Empty when nothing is pending.
	NextDay          string    `json:"next_day"`
	NextAmount       string    `json:"next_amount_minor"`
	PendingTransfers int       `json:"pending_transfers"`
	AsOf             time.Time `json:"as_of"`
}

// AvailableOn gives the day on which a payment of the given day can be used: the next working day.
// It does not know public holidays.
func AvailableOn(day time.Time) time.Time {
	day = day.AddDate(0, 0, 1)
	for day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
		day = day.AddDate(0, 0, 1)
	}
	return day
}

func (f Financial) Balance(ctx context.Context, p identity.Principal) (Balance, error) {
	return f.BalanceAt(ctx, p, time.Now())
}

// BalanceAt is Balance as it will be at a moment, if nothing else happens.
func (f Financial) BalanceAt(ctx context.Context, p identity.Principal, at time.Time) (b Balance, e error) {
	b = Balance{Currency: "NGN", Mode: "sandbox", AsOf: at.UTC()}
	if !p.Allows("read") {
		return b, ErrForbidden
	}
	var total, held, pending, next int64
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// Lagos has no summer time, so its date is enough to compare with. The longest wait is from Friday to Monday.
		// A payment adds to what the merchant has, and its fee takes away.
		const net = "case when a.id=j.credit_account then j.amount_minor else -j.amount_minor end"
		const paid = `from cufs.journal j join cufs.ledger_accounts a on a.tenant_id=j.tenant_id and a.mode=j.mode and a.id in (j.credit_account,j.debit_account)
   where j.tenant_id=$1 and j.mode='sandbox' and a.code='SIM_MERCHANT_PAYABLE'`
		var today time.Time
		if e := tx.QueryRow(ctx, "select coalesce(sum("+net+"),0)::bigint,($2::timestamptz at time zone 'Africa/Lagos')::date "+paid, p.TenantID, at).Scan(&total, &today); e != nil {
			return e
		}
		if e := tx.QueryRow(ctx, `select coalesce(sum(amount_minor),0)::bigint,count(*) filter (where kind='transfer' and state='approval_pending') from cufs.intents
   where tenant_id=$1 and mode='sandbox' and kind in ('refund','transfer') and state in ('approval_pending','approved')`, p.TenantID).Scan(&held, &b.PendingTransfers); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, "select (j.created_at at time zone 'Africa/Lagos')::date,sum("+net+")::bigint "+paid+" and j.created_at>$2::timestamptz-interval '5 days' group by 1 order by 1", p.TenantID, at)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var day time.Time
			var amount int64
			if e := rows.Scan(&day, &amount); e != nil {
				return e
			}
			free := AvailableOn(day)
			if !free.After(today) {
				continue
			}
			pending += amount
			if name := free.Format(time.DateOnly); b.NextDay == "" || b.NextDay == name {
				b.NextDay = name
				next += amount
			}
		}
		return rows.Err()
	})
	text := func(n int64) string { return strconv.FormatInt(n, 10) }
	b.PayableMinor, b.Available, b.Pending, b.Held, b.NextAmount = text(total), text(total-pending-held), text(pending), text(held), text(next)
	return
}
