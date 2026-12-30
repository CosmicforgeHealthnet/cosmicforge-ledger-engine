package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// LedgerAccount is an account with everything that was ever posted to it. Its balance is on its normal side. The financial
// accounts of one type and currency are one row together, without an id: a shop can have thousands.
type LedgerAccount struct {
	ID          *string `json:"id"`
	Code        string  `json:"code"`
	Name        string  `json:"name"`
	Class       string  `json:"class"`
	Currency    string  `json:"currency"`
	Accounts    int     `json:"accounts"` // how many the row adds up
	RecipientID *string `json:"recipient_id"`
	AccountName *string `json:"account_name"` // of the receiver
	Normal      string  `json:"normal_side"`
	Debits      string  `json:"debits_minor"`
	Credits     string  `json:"credits_minor"`
	Balance     string  `json:"balance_minor"`
}

// LedgerAccounts is the trial balance: in every currency, all debits together are all credits together.
func (f Financial) LedgerAccounts(ctx context.Context, p identity.Principal) (out []LedgerAccount, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select g.id::text,a.code,'','',a.currency,count(*)::integer,a.recipient_id::text,r.holder,a.normal_side,coalesce(sum(t.debits),0)::text,coalesce(sum(t.credits),0)::text,
    (case a.normal_side when 'debit' then 1 else -1 end*(coalesce(sum(t.debits),0)-coalesce(sum(t.credits),0)))::text from cufs.ledger_accounts a left join cufs.recipients r on (r.tenant_id,r.mode,r.id)=(a.tenant_id,a.mode,a.recipient_id)
    left join (select l.account_id,sum(l.amount_minor) filter (where l.side='debit') as debits,sum(l.amount_minor) filter (where l.side='credit') as credits from cufs.ledger_lines l where l.tenant_id=$1 and l.mode='sandbox' group by 1) t on t.account_id=a.id
    cross join lateral (select case when a.account_id is null then a.id end as id) g
    where a.tenant_id=$1 and a.mode='sandbox' group by g.id,a.code,a.currency,a.recipient_id,r.holder,a.normal_side order by g.id is null,a.recipient_id is not null,a.code,a.currency,r.holder,g.id`, p.TenantID)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]LedgerAccount{}, rows, pgx.RowToStructByPos[LedgerAccount])
		for i := range out {
			out[i].Name, out[i].Class = financial.AccountNames[out[i].Code], financial.AccountClass(out[i].Code)
		}
		return e
	})
	return
}

// LedgerEntry is one posting with all its lines.
type LedgerEntry struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	CreatedAt  time.Time       `json:"created_at"`
	SourceID   *string         `json:"source_id"` // the payment, refund, transfer, settlement, dispute or ledger request behind it
	Reverses   *string         `json:"reverses"`
	ReversedBy *string         `json:"reversed_by"`
	Lines      json.RawMessage `json:"lines"`
}
type LedgerFilter struct {
	From, To, Kind string
	Limit, Offset  int
}

const ledgerWhere = ` where l.tenant_id=$1 and l.mode='sandbox' and ($2='' or l.created_at>=(nullif($2,'')::date::timestamp at time zone 'Africa/Lagos')) and ($3='' or l.created_at<((nullif($3,'')::date+1)::timestamp at time zone 'Africa/Lagos'))`

// LedgerEntries lists the ledger, the newest entry first.
func (f Financial) LedgerEntries(ctx context.Context, p identity.Principal, in LedgerFilter) (out []LedgerEntry, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	const heads = " from cufs.ledger_lines l" + ledgerWhere + " and l.line=1 and ($4='' or l.kind=$4)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*)"+heads, p.TenantID, in.From, in.To, in.Kind).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, `select h.entry_id::text,h.kind,h.created_at,h.source_id::text,h.reverses::text,(select v.id::text from cufs.postings v where v.tenant_id=$1 and v.mode='sandbox' and v.reverses=h.entry_id),
    (select jsonb_agg(jsonb_strip_nulls(jsonb_build_object('account_id',a.id,'code',a.code,'recipient_id',a.recipient_id,'financial_account_id',a.account_id,'side',x.side,'amount_minor',x.amount_minor,'currency',x.currency)) order by x.line) from cufs.ledger_lines x
     join cufs.ledger_accounts a on a.tenant_id=x.tenant_id and a.mode=x.mode and a.id=x.account_id where x.tenant_id=$1 and x.mode='sandbox' and x.entry_id=h.entry_id)
    from (select l.*`+heads+` order by l.created_at desc,l.entry_id desc limit $5 offset $6) h order by h.created_at desc,h.entry_id desc`, p.TenantID, in.From, in.To, in.Kind, in.Limit, in.Offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]LedgerEntry{}, rows, pgx.RowToStructByPos[LedgerEntry])
		return e
	})
	return
}

// MaxExport is how many lines one file can have.
const MaxExport = 50000

// LedgerLine is one line of the exported books.
type LedgerLine struct {
	At                                       time.Time
	Entry, Kind, Code, Receiver, Side        string
	Amount                                   int64
	Currency, Source, Reverses, AccountIdent string
}

// ExportLedger gives every line of a period, the oldest first.
func (f Financial) ExportLedger(ctx context.Context, p identity.Principal, from, to string) (out []LedgerLine, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select l.created_at,l.entry_id::text,l.kind,a.code,coalesce(a.recipient_id::text,''),l.side,l.amount_minor,l.currency,coalesce(l.source_id::text,''),coalesce(l.reverses::text,''),a.id::text
    from cufs.ledger_lines l join cufs.ledger_accounts a on a.tenant_id=l.tenant_id and a.mode=l.mode and a.id=l.account_id`+ledgerWhere+" order by l.created_at,l.entry_id,l.line limit $4", p.TenantID, from, to, MaxExport+1)
		if e != nil {
			return e
		}
		out, e = pgx.CollectRows(rows, pgx.RowToStructByPos[LedgerLine])
		if e == nil && len(out) > MaxExport {
			e = ErrTooManyEntries
		}
		return e
	})
	return
}

// LedgerPeriod is a closed period. Balances are debits less credits.
type LedgerPeriod struct {
	ID       string          `json:"id"`
	From     string          `json:"from"`
	To       string          `json:"to"`
	Entries  int             `json:"entries"`
	ClosedBy string          `json:"closed_by"`
	ClosedAt time.Time       `json:"closed_at"`
	Balances json.RawMessage `json:"balances"`
}

const ledgerPeriods = `select p.id::text,p.from_day::text,p.to_day::text,p.entries,p.closed_by,p.closed_at,(select coalesce(jsonb_agg(jsonb_strip_nulls(jsonb_build_object('account_id',s.id,'code',s.code,'currency',s.currency,'recipient_id',s.recipient_id,
  'opening_minor',s.opening::text,'debits_minor',s.debits::text,'credits_minor',s.credits::text,'closing_minor',s.closing::text)) order by s.id is null,s.recipient_id is not null,s.code,s.currency,s.id),'[]')
  from (select case when a.account_id is null then a.id end as id,a.code,a.currency,a.recipient_id,sum(b.opening_minor) as opening,sum(b.debits_minor) as debits,sum(b.credits_minor) as credits,sum(b.closing_minor) as closing
   from cufs.ledger_period_balances b join cufs.ledger_accounts a on (a.tenant_id,a.mode,a.id)=(b.tenant_id,b.mode,b.account_id) where (b.tenant_id,b.mode,b.period_id)=(p.tenant_id,p.mode,p.id) group by 1,2,3,4) s) from cufs.ledger_periods p where p.tenant_id=$1 and p.mode='sandbox'`

func readPeriods(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]LedgerPeriod, error) {
	rows, e := tx.Query(ctx, ledgerPeriods+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]LedgerPeriod{}, rows, pgx.RowToStructByPos[LedgerPeriod])
}

// LedgerPeriods lists what was closed, the latest first.
func (f Financial) LedgerPeriods(ctx context.Context, p identity.Principal, limit, offset int) (out []LedgerPeriod, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.ledger_periods where tenant_id=$1 and mode='sandbox'", p.TenantID).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readPeriods(ctx, tx, " order by p.to_day desc limit $2 offset $3", p.TenantID, limit, offset)
		return e
	})
	return
}

// ClosePeriod closes every open day up to the given one. It cannot be undone: a later mistake is corrected with a new entry.
func (f Financial) ClosePeriod(ctx context.Context, p identity.Principal, to string) (out LedgerPeriod, e error) {
	if !p.Allows("approve") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var id *string
		if e := tx.QueryRow(ctx, "select cufs.close_period($1::text::date,$2)::text", to, Actor(p)).Scan(&id); e != nil {
			return e
		}
		if id == nil {
			return ErrCannotClose
		}
		if e := one(&out)(readPeriods(ctx, tx, " and p.id=$2", p.TenantID, *id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "ledger.closed", *id)
	})
	return
}
