package store

import (
	"context"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Balance says where the money of a merchant is. Total = available + pending + held. Amounts are text,
// because sums can pass what browsers count exactly. Available is below zero when refunds return more than their payments brought
// in (by their fees), or when a dispute takes money that was already paid out.
type Balance struct {
	Currency     string `json:"currency"`
	Mode         string `json:"mode"`
	PayableMinor string `json:"simulated_payable_minor"` // all confirmed payments, after fees and shares, less what was settled
	Available    string `json:"available_minor"`
	Pending      string `json:"pending_minor"` // confirmed, but usable from the next working day
	Held         string `json:"held_minor"`    // refunds and transfers that wait for approval or did not finish yet, open disputes, and settlements on their way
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

// payable are the two-line entries of what the merchant has. Together with splits, moves and reversals they are the whole account: see money.
const (
	net     = "case when a.id=j.credit_account then j.amount_minor else -j.amount_minor end"
	payable = `from cufs.journal j join cufs.ledger_accounts a on a.tenant_id=j.tenant_id and a.mode=j.mode and a.id in (j.credit_account,j.debit_account)
   where j.tenant_id=$1 and j.mode='sandbox' and a.code='SIM_MERCHANT_PAYABLE'`
	// returned is what refunds take back of the payment that an entry belongs to.
	returned = `(select coalesce(sum(r.amount_minor),0) from cufs.intents r where r.tenant_id=j.tenant_id and r.mode=j.mode and r.payment_id=j.intent_id and r.state in ` + taken + `)`
)

// held money belongs to the merchant but waits for refunds, transfers, disputes and settlements.
type funds struct {
	total, refunds, transfers, disputes, settlements int64
	waiting                                          int // transfers that wait for approval
}

func (m funds) held() int64 { return m.refunds + m.transfers + m.disputes + m.settlements }

func money(ctx context.Context, tx pgx.Tx, tenant string) (m funds, e error) {
	if e = tx.QueryRow(ctx, "select coalesce((select cufs.credit_of(tenant_id,mode,id) from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and code='SIM_MERCHANT_PAYABLE'),0)", tenant).Scan(&m.total); e != nil {
		return m, e
	}
	e = tx.QueryRow(ctx, `select coalesce(sum(amount_minor) filter (where kind='refund'),0)::bigint,coalesce(sum(amount_minor) filter (where kind='transfer' and not from_shares),0)::bigint,
   count(*) filter (where kind='transfer' and state='approval_pending'),
   (select coalesce(sum(amount_minor),0)::bigint from cufs.disputes where tenant_id=$1 and mode='sandbox' and `+openDispute+`),
   (select coalesce(sum(amount_minor),0)::bigint from cufs.settlements where tenant_id=$1 and mode='sandbox' and state='processing') from cufs.intents
   where tenant_id=$1 and mode='sandbox' and kind in ('refund','transfer') and state in `+held, tenant).Scan(&m.refunds, &m.transfers, &m.waiting, &m.disputes, &m.settlements)
	return m, e
}

func (f Financial) Balance(ctx context.Context, p identity.Principal) (Balance, error) {
	return f.BalanceAt(ctx, p, f.now())
}

// BalanceAt is Balance as it will be at a moment, if nothing else happens.
func (f Financial) BalanceAt(ctx context.Context, p identity.Principal, at time.Time) (b Balance, e error) {
	if !p.Allows("read") {
		return b, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var e error
		b, _, e = balance(ctx, tx, p.TenantID, at)
		return e
	})
	return
}

// balance also gives the available money as a number.
func balance(ctx context.Context, tx pgx.Tx, tenant string, at time.Time) (b Balance, available int64, e error) {
	b = Balance{Currency: "NGN", Mode: "sandbox", AsOf: at.UTC()}
	m, e := money(ctx, tx, tenant)
	if e != nil {
		return b, 0, e
	}
	// The longest wait is from Friday to Monday.
	// A refund or a share takes the money of its own payment first, so that much is not on its way any more.
	rows, e := tx.Query(ctx, "select "+confirmedOn+",(sum("+net+")-coalesce(sum("+returned+") filter (where j.entry='payment'),0)-coalesce(sum("+shared("j", "intent_id")+") filter (where j.entry='payment'),0))::bigint "+payable+" and j.entry in ('payment','fee') and j.created_at>$2::timestamptz-interval '5 days' group by 1 order by 1", tenant, at)
	if e != nil {
		return b, 0, e
	}
	defer rows.Close()
	today := lagosDate(at)
	var pending, next int64
	for rows.Next() {
		var day time.Time
		var amount int64
		if e = rows.Scan(&day, &amount); e != nil {
			return b, 0, e
		}
		free := AvailableOn(day)
		if !free.After(today) || amount <= 0 {
			continue
		}
		pending += amount
		if name := free.Format(time.DateOnly); b.NextDay == "" || b.NextDay == name {
			b.NextDay = name
			next += amount
		}
	}
	available = m.total - pending - m.held()
	b.PayableMinor, b.Available, b.Pending, b.Held, b.NextAmount, b.PendingTransfers = kobo(m.total), kobo(available), kobo(pending), kobo(m.held()), kobo(next), m.waiting
	return b, available, rows.Err()
}
