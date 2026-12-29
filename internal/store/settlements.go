package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	ErrNothingToSettle   = errors.New("nothing to settle")
	ErrNoBankAccount     = errors.New("no approved bank account")
	ErrSettlementChanged = errors.New("settlement changed")
	ErrNotEnoughFunds    = errors.New("not enough available")
)

// Settlement is a batch of payments that is paid out together. The amount is gross - fees - refunds - transfers - disputes +
// adjustments + earlier.
// Draft and ready batches are worked out on every request: their ID is the day they are due, and their figures can change.
// Starting a ready one stores it: it is processing until the bank answers, then paid or failed. The payments of a failed one join the next.
type Settlement struct {
	ID        string `json:"id"`
	Reference string `json:"reference"`
	State     string `json:"state"` // draft, ready, processing, paid, failed or reconciled
	Due       string `json:"due"`
	Gross     string `json:"gross_minor"`
	Fees      string `json:"fees_minor"`
	Refunds   string `json:"refunds_minor"`   // given back, or held for it, of this batch's payments and since the last settlement
	Transfers string `json:"transfers_minor"` // sent since the last settlement, or held for it
	Disputes  string `json:"disputes_minor"`  // held for open disputes
	// Shares that this batch's payments gave to others, and since the last settlement money set aside and corrections. Below zero: they took money away.
	Adjustments string     `json:"adjustments_minor"`
	Earlier     string     `json:"earlier_minor"` // left from before; below zero when it must first make up for a shortfall or a lost dispute
	Amount      string     `json:"amount_minor"`
	Payments    int        `json:"payments"`
	Bank        string     `json:"bank"` // empty when the shop has no approved account
	Last4       string     `json:"last4"`
	PaidAt      *time.Time `json:"paid_at"`
	MatchedAt   *time.Time `json:"matched_at"`
	StartedAt   *time.Time `json:"started_at"`
	Failure     string     `json:"failure_reason,omitempty"`
}
type SettlementFilter struct {
	Query, State, From, To string
	Limit, Offset          int
}

func kobo(n int64) string { return strconv.FormatInt(n, 10) }
func lagosDate(at time.Time) time.Time {
	y, m, d := at.UTC().Add(time.Hour).Date() // Lagos has no summer time
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// paidBy gives the last day whose payments are available today.
func paidBy(today time.Time) time.Time {
	day := today.AddDate(0, 0, -1)
	for AvailableOn(day).After(today) {
		day = day.AddDate(0, 0, -1)
	}
	return day
}

const (
	confirmedOn = "(j.created_at at time zone 'Africa/Lagos')::date"
	unsettled   = `from cufs.intents join cufs.journal j on (j.tenant_id,j.mode,j.intent_id)=(intents.tenant_id,intents.mode,intents.id) and j.entry='payment'
  where intents.tenant_id=$1 and intents.mode='sandbox' and intents.state='sandbox_confirmed'
  and not exists(select 1 from cufs.settled_payments s where (s.tenant_id,s.mode,s.payment_id)=(intents.tenant_id,intents.mode,intents.id))`
	settlement = `select s.id::text,s.reference,s.state,s.due::text,s.gross_minor::text,s.fees_minor::text,s.refunds_minor::text,s.transfers_minor::text,s.disputes_minor::text,s.adjustments_minor::text,s.earlier_minor::text,s.amount_minor::text,
  s.payments,b.bank,b.last4,s.paid_at,s.matched_at,coalesce(s.started_at,s.paid_at),coalesce(s.failure,'') from cufs.settlements s join cufs.bank_accounts b on (b.tenant_id,b.mode,b.id)=(s.tenant_id,s.mode,s.bank_account_id)
  where s.tenant_id=$1 and s.mode='sandbox'`
	// lastSettled is when the figures of the last settlement were worked out. What happened later belongs to the next one.
	lastSettled = `coalesce((select max(coalesce(s.started_at,s.paid_at)) from cufs.settlements s where s.tenant_id=$1 and s.mode='sandbox' and s.state<>'failed'),'-infinity')`
)

// payoutLock makes everything that takes money from a shop's balance take turns.
func payoutLock(ctx context.Context, tx pgx.Tx, tenant string) error {
	_, e := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtextextended($1,15))", tenant)
	return e
}

// batch is an open settlement with its figures as numbers.
type batch struct {
	due                                                                       time.Time
	ready                                                                     bool
	gross, fees, refunds, transfers, disputes, adjustments, earlier, payments int64
}

func (b batch) amount() int64 {
	return b.gross - b.fees - b.refunds - b.transfers - b.disputes + b.adjustments + b.earlier
}

// openBatches gives the batches that are not paid yet, the first one due first. Everything already due is one batch.
func openBatches(ctx context.Context, tx pgx.Tx, tenant string, at time.Time) (out []batch, e error) {
	today := lagosDate(at)
	rows, e := tx.Query(ctx, "select "+confirmedOn+",count(*),sum(intents.amount_minor)::bigint,coalesce(sum(intents.fee_minor),0)::bigint,coalesce(sum("+returned+"),0)::bigint,coalesce(sum("+shared("intents", "id")+"),0)::bigint "+unsettled+" group by 1 order by 1", tenant)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var returns int64             // what refunds take back of the unpaid payments
	var shares int64              // what others got of them
	var open, excess, extra int64 // what the unpaid payments brought in; what refunds and shares take beyond that
	for rows.Next() {
		var day time.Time
		var n, gross, fees, back, given int64
		if e = rows.Scan(&day, &n, &gross, &fees, &back, &given); e != nil {
			return nil, e
		}
		due := AvailableOn(day)
		ready := !due.After(today)
		if k := len(out) - 1; k < 0 || (!out[k].due.Equal(due) && !(ready && out[k].ready)) {
			out = append(out, batch{due: due, ready: ready})
		}
		b := &out[len(out)-1]
		b.gross, b.fees, b.payments = b.gross+gross, b.fees+fees, b.payments+n
		if !ready { // a later day never owes; the first batch makes up for it
			over := max(0, back-(gross-fees))
			back, excess = back-over, excess+over
			over = max(0, given-(gross-fees-back))
			given, extra = given-over, extra+over
		}
		b.refunds += back
		b.adjustments -= given
		returns += back
		shares += given
		open += gross - fees
	}
	if e = rows.Err(); e != nil || len(out) == 0 {
		return out, e
	}
	m, e := money(ctx, tx, tenant)
	if e != nil {
		return nil, e
	}
	// What else went out since the last settlement, or waits to: transfers, and refunds of payments that were settled before.
	var refunds, transfers int64
	if e = tx.QueryRow(ctx, `select coalesce(sum(i.amount_minor) filter (where i.kind='refund'),0)::bigint,coalesce(sum(i.amount_minor) filter (where i.kind='transfer'),0)::bigint
   from cufs.intents i left join cufs.executions x on (x.tenant_id,x.mode,x.intent_id)=(i.tenant_id,i.mode,i.id) where i.tenant_id=$1 and i.mode='sandbox' and i.kind in ('refund','transfer') and not i.from_shares
   and (i.state in `+held+` or (i.state='succeeded' and x.finished_at>`+lastSettled+`))
   and (i.payment_id is null or exists(select 1 from cufs.settled_payments s where (s.tenant_id,s.mode,s.payment_id)=(i.tenant_id,i.mode,i.payment_id)))`, tenant).Scan(&refunds, &transfers); e != nil {
		return nil, e
	}
	refunds += excess
	// Moves, reversals, and splits of payments that were settled before.
	var adjustments int64
	if e = tx.QueryRow(ctx, `select coalesce(sum(case l.side when 'credit' then l.amount_minor else -l.amount_minor end),0)::bigint from cufs.postings p
   join cufs.posting_lines l on (l.tenant_id,l.mode,l.posting_id)=(p.tenant_id,p.mode,p.id) join cufs.ledger_accounts a on (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id)
   where p.tenant_id=$1 and p.mode='sandbox' and a.code='SIM_MERCHANT_PAYABLE' and p.created_at>`+lastSettled+`
   and (p.payment_id is null or exists(select 1 from cufs.settled_payments s where (s.tenant_id,s.mode,s.payment_id)=(p.tenant_id,p.mode,p.payment_id)))`, tenant).Scan(&adjustments); e != nil {
		return nil, e
	}
	adjustments -= extra
	// The first batch carries those, what is held and what is left from before. A shortfall moves on to the next.
	out[0].refunds, out[0].transfers, out[0].disputes = out[0].refunds+refunds, transfers, m.disputes
	out[0].adjustments += adjustments
	// All batches together are exactly the money that is not held.
	out[0].earlier = m.total - m.held() - (open - returns - shares - refunds - transfers - m.disputes + adjustments)
	for i := 1; i < len(out); i++ {
		out[i].earlier = min(0, out[i-1].amount())
	}
	return out, nil
}
func reference(due time.Time) string { return "STL-" + due.Format("20060102") }

// Settlements gives one page of batches, the newest first, and how many match in total.
func (f Financial) Settlements(ctx context.Context, p identity.Principal, filter SettlementFilter) (out []Settlement, total int, e error) {
	out = []Settlement{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	query := strings.ToLower(filter.Query)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		open, e := openBatches(ctx, tx, p.TenantID, f.now())
		if e != nil {
			return e
		}
		bank, last4, _, e := defaultBank(ctx, tx, p.TenantID)
		if e != nil && !errors.Is(e, ErrNoBankAccount) {
			return e
		}
		for i := len(open) - 1; i >= 0; i-- {
			b, state := open[i], "draft"
			if b.ready {
				state = "ready"
			}
			due := b.due.Format(time.DateOnly)
			if (filter.State != "" && filter.State != state) || (filter.From != "" && due < filter.From) || (filter.To != "" && due > filter.To) || !strings.Contains(strings.ToLower(reference(b.due)), query) {
				continue
			}
			out = append(out, Settlement{ID: due, Reference: reference(b.due), State: state, Due: due, Gross: kobo(b.gross), Fees: kobo(b.fees), Refunds: kobo(b.refunds), Transfers: kobo(b.transfers),
				Disputes: kobo(b.disputes), Adjustments: kobo(b.adjustments), Earlier: kobo(b.earlier), Amount: kobo(b.amount()), Payments: int(b.payments), Bank: bank, Last4: last4})
		}
		const where = " and ($2='' or s.state=$2) and ($3='' or strpos(lower(s.reference),$3)>0) and ($4='' or s.due>=nullif($4,'')::date) and ($5='' or s.due<=nullif($5,'')::date)"
		args := []any{p.TenantID, filter.State, query, filter.From, filter.To}
		if e = tx.QueryRow(ctx, "select count(*) from cufs.settlements s where s.tenant_id=$1 and s.mode='sandbox'"+where, args...).Scan(&total); e != nil {
			return e
		}
		// Open batches come first, so they shift the pages of the stored ones.
		shown := len(out)
		total += shown
		from, to := min(filter.Offset, shown), min(filter.Offset+filter.Limit, shown)
		out = out[from:to]
		rows, e := tx.Query(ctx, settlement+where+" order by coalesce(s.started_at,s.paid_at) desc,s.id desc limit $6 offset $7", append(args, filter.Limit-len(out), max(0, filter.Offset-shown))...)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows(out, rows, pgx.RowToStructByPos[Settlement])
		return e
	})
	return
}
func storedSettlement(ctx context.Context, tx pgx.Tx, tenant, id string) (Settlement, error) {
	rows, e := tx.Query(ctx, settlement+" and s.id=$2", tenant, id)
	if e != nil {
		return Settlement{}, e
	}
	out, e := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Settlement])
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return out, e
}

// Settlement gives a batch that was started.
func (f Financial) Settlement(ctx context.Context, p identity.Principal, id string) (out Settlement, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var e error
		out, e = storedSettlement(ctx, tx, p.TenantID, id)
		return e
	})
	return
}

// SettlementPayments lists the payments of a batch. The ID of an open batch is the day it is due.
func (f Financial) SettlementPayments(ctx context.Context, p identity.Principal, id string, limit, offset int) (out []Intent, total int, e error) {
	out = []Intent{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		from, args := unsettled+" and "+confirmedOn+" between $2 and $3", []any{p.TenantID}
		if due, e := time.Parse(time.DateOnly, id); e == nil {
			open, e := openBatches(ctx, tx, p.TenantID, f.now())
			if e != nil {
				return e
			}
			k := -1
			for i, b := range open {
				if b.due.Equal(due) {
					k = i
				}
			}
			if k < 0 {
				return ErrNotFound // paid meanwhile, or nothing is due that day
			}
			first, last := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), paidBy(due)
			if open[k].ready {
				last = paidBy(lagosDate(f.now()))
			} else {
				first = paidBy(due.AddDate(0, 0, -1)).AddDate(0, 0, 1)
			}
			args = append(args, first, last)
		} else {
			if _, e := storedSettlement(ctx, tx, p.TenantID, id); e != nil {
				return e
			}
			from = `from cufs.settlement_payments s join cufs.intents on (intents.tenant_id,intents.mode,intents.id)=(s.tenant_id,s.mode,s.payment_id) where s.tenant_id=$1 and s.mode='sandbox' and s.settlement_id=$2`
			args = append(args, id)
		}
		if e := tx.QueryRow(ctx, "select count(*) "+from, args...).Scan(&total); e != nil {
			return e
		}
		n := len(args)
		rows, e := tx.Query(ctx, fmt.Sprintf("select %s %s order by intents.updated_at desc,intents.id desc limit $%d offset $%d", intentColumns, from, n+1, n+2), append(args, limit, offset)...)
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
func defaultBank(ctx context.Context, tx pgx.Tx, tenant string) (bank, last4, id string, e error) {
	e = tx.QueryRow(ctx, "select bank,last4,id::text from cufs.bank_accounts where tenant_id=$1 and mode='sandbox' and is_default", tenant).Scan(&bank, &last4, &id)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNoBankAccount
	}
	return
}

// PaySettlement starts to pay the batch that is due to the shop's default bank account. Expected is the amount that the
// person saw: if it changed meanwhile, nothing happens. The money is held, and the worker sends it.
func (f Financial) PaySettlement(ctx context.Context, p identity.Principal, expected string) (out Settlement, e error) {
	if !p.Allows("simulate") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		now := f.now()
		open, e := openBatches(ctx, tx, p.TenantID, now)
		if e != nil {
			return e
		}
		if len(open) == 0 || !open[0].ready || open[0].amount() <= 0 {
			return ErrNothingToSettle
		}
		b := open[0]
		if kobo(b.amount()) != expected {
			return ErrSettlementChanged
		}
		_, _, bank, e := defaultBank(ctx, tx, p.TenantID)
		if e != nil {
			return e
		}
		if e = settlementAllowed(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var id string
		if e = tx.QueryRow(ctx, `insert into cufs.settlements(tenant_id,mode,reference,due,state,paid_at,gross_minor,fees_minor,refunds_minor,transfers_minor,disputes_minor,adjustments_minor,earlier_minor,amount_minor,payments,bank_account_id,paid_by)
    values($1,'sandbox',$2,$3,'processing',null,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) returning id::text`,
			p.TenantID, reference(b.due), b.due, b.gross, b.fees, b.refunds, b.transfers, b.disputes, b.adjustments, b.earlier, b.amount(), b.payments, bank, Actor(p)).Scan(&id); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "insert into cufs.settlement_payments(tenant_id,mode,payment_id,settlement_id) select $1,'sandbox',intents.id,$2 "+unsettled+" and "+confirmedOn+"<=$3", p.TenantID, id, paidBy(lagosDate(now))); e != nil {
			return e
		}
		if out, e = storedSettlement(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "settlement.processing", id)
	})
	return
}

// MatchSettlement pretends that the payout was found on the bank statement.
func (f Financial) MatchSettlement(ctx context.Context, p identity.Principal, id string) (out Settlement, e error) {
	if !p.Allows("simulate") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		changed, e := tx.Exec(ctx, "update cufs.settlements set state='reconciled',matched_by=$3,matched_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 and state='paid'", p.TenantID, id, Actor(p))
		if e != nil {
			return e
		}
		if out, e = storedSettlement(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		if changed.RowsAffected() == 0 {
			if out.State != "reconciled" { // not paid yet, or never
				return ErrConflict
			}
			return nil
		}
		return f.event(ctx, tx, p, "settlement.reconciled", id)
	})
	return
}
