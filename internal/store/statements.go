package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	ErrDayNotOver         = errors.New("the last day of the statement is not over")
	ErrStatementFollows   = errors.New("a statement follows the one before it")
	ErrNoNewDays          = errors.New("every finished day has a statement")
	ErrLineMatched        = errors.New("matched already")
	ErrLineWaiting        = errors.New("a correction of this line waits for approval")
	ErrDifferentAmount    = errors.New("the entries have another amount than the line")
	ErrCorrectionTheOther = errors.New("this correction goes the other way")
)

// BankStatement is a statement that was imported, and how much of it was found in the ledger.
type BankStatement struct {
	ID         string    `json:"id"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Opening    int64     `json:"opening_minor"`
	Closing    int64     `json:"closing_minor"`
	Lines      int       `json:"lines"`
	Matched    int       `json:"matched"`
	ImportedBy string    `json:"imported_by"`
	ImportedAt time.Time `json:"imported_at"`
}

const bankStatements = `select b.id::text,b.from_day::text,b.to_day::text,b.opening_minor,b.closing_minor,b.lines,
  (select count(distinct m.line) from cufs.bank_matches m where (m.tenant_id,m.mode,m.statement_id)=(b.tenant_id,b.mode,b.id))::integer,b.imported_by,b.imported_at from cufs.bank_statements b where b.tenant_id=$1 and b.mode='sandbox'`

func readStatements(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]BankStatement, error) {
	rows, e := tx.Query(ctx, bankStatements+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]BankStatement{}, rows, pgx.RowToStructByPos[BankStatement])
}

// BankStatements lists them, the newest first.
func (f Financial) BankStatements(ctx context.Context, p identity.Principal, limit, offset int) (out []BankStatement, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.bank_statements where tenant_id=$1 and mode='sandbox'", p.TenantID).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readStatements(ctx, tx, " order by b.to_day desc limit $2 offset $3", p.TenantID, limit, offset)
		return e
	})
	return
}

// ImportBankStatement keeps a statement and matches what it can, also on older ones: an entry can be written after the bank showed it.
func (f Financial) ImportBankStatement(ctx context.Context, p identity.Principal, in financial.BankStatement, key string) (out BankStatement, replay bool, e error) {
	if !p.Allows("simulate") {
		return out, false, ErrForbidden
	}
	if in.Validate() != nil {
		return out, false, ErrInvalid
	}
	hash := fingerprint(in)
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var id, old string
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.bank_statements where tenant_id=$1 and mode='sandbox' and imported_by=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return one(&out)(readStatements(ctx, tx, " and b.id=$2", p.TenantID, id))
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if in.To >= lagosDate(f.now()).Format(time.DateOnly) {
			return ErrDayNotOver
		}
		last, e := readStatements(ctx, tx, " order by b.to_day desc limit 1", p.TenantID)
		if e != nil {
			return e
		}
		if len(last) == 1 && (in.From != nextDay(last[0].To) || in.OpeningMinor != last[0].Closing) {
			return ErrStatementFollows
		}
		if e = tx.QueryRow(ctx, "insert into cufs.bank_statements(tenant_id,mode,from_day,to_day,opening_minor,closing_minor,lines,imported_by,request_key,request_hash) values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,$9) returning id::text",
			p.TenantID, in.From, in.To, in.OpeningMinor, in.ClosingMinor, len(in.Lines), Actor(p), key, hash).Scan(&id); e != nil {
			return e
		}
		var days, references, descriptions []string
		var amounts []int64
		for _, l := range in.Lines {
			days, amounts, references, descriptions = append(days, l.Day), append(amounts, l.AmountMinor), append(references, l.Reference), append(descriptions, l.Description)
		}
		if _, e = tx.Exec(ctx, `insert into cufs.bank_lines(tenant_id,mode,statement_id,line,day,amount_minor,reference,description)
   select $1,'sandbox',$2,n,d::date,a,r,t from unnest($3::text[],$4::bigint[],$5::text[],$6::text[]) with ordinality as x(d,a,r,t,n)`, p.TenantID, id, days, amounts, references, descriptions); e != nil {
			return e
		}
		if e = f.event(ctx, tx, p, "bank_statement.imported", id); e != nil {
			return e
		}
		// Two lines with the same reference and amount take two entries, the oldest first; without a second entry the second line stays open.
		if _, e = tx.Exec(ctx, `with lines as (select l.statement_id,l.line,lower(l.reference) as ref,l.amount_minor,row_number() over (partition by lower(l.reference),l.amount_minor order by l.day,l.statement_id,l.line) as n
    from cufs.bank_lines l where l.tenant_id=$1 and l.mode='sandbox' and l.reference<>'' and not exists(select 1 from cufs.bank_matches m where (m.tenant_id,m.mode,m.statement_id,m.line)=(l.tenant_id,l.mode,l.statement_id,l.line))
     and not exists(select 1 from cufs.ledger_requests q where (q.tenant_id,q.mode,q.statement_id,q.line)=(l.tenant_id,l.mode,l.statement_id,l.line) and q.state='approval_pending')),
   entries as materialized (select e.entry_id,e.amount_minor,r.ref,row_number() over (partition by r.ref,e.amount_minor order by e.created_at,e.entry_id) as n
    from cufs.clearing_entries e cross join lateral (select distinct unnest(e.refs) as ref) r where e.tenant_id=$1 and e.mode='sandbox' and not e.matched)
   insert into cufs.bank_matches(tenant_id,mode,entry_id,statement_id,line,how,matched_by) select $1,'sandbox',e.entry_id,l.statement_id,l.line,'reference',$2 from lines l join entries e using(ref,amount_minor,n) on conflict do nothing`, p.TenantID, Actor(p)); e != nil {
			return e
		}
		if e = f.foundSettlements(ctx, tx, p); e != nil {
			return e
		}
		return one(&out)(readStatements(ctx, tx, " and b.id=$2", p.TenantID, id))
	})
	return
}
func nextDay(day string) string {
	d, _ := time.Parse(time.DateOnly, day)
	return d.AddDate(0, 0, 1).Format(time.DateOnly)
}

// foundSettlements marks the paid settlements that are on a statement now.
func (f Financial) foundSettlements(ctx context.Context, tx pgx.Tx, p identity.Principal) error {
	rows, e := tx.Query(ctx, `update cufs.settlements s set state='reconciled',matched_by=$2,matched_at=now() where s.tenant_id=$1 and s.mode='sandbox' and s.state='paid'
   and exists(select 1 from cufs.journal j join cufs.bank_matches m on (m.tenant_id,m.mode,m.entry_id)=(j.tenant_id,j.mode,j.id) where (j.tenant_id,j.mode,j.settlement_id)=(s.tenant_id,s.mode,s.id)) returning s.id::text`, p.TenantID, Actor(p))
	if e != nil {
		return e
	}
	ids, e := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, id := range ids {
		if e == nil {
			e = f.event(ctx, tx, p, "settlement.reconciled", id)
		}
	}
	return e
}

// SampleBankStatement is what the test bank would send for the days without a statement: exactly what the ledger expects.
// Change a line before importing it, to see what a difference looks like.
func (f Financial) SampleBankStatement(ctx context.Context, p identity.Principal) (out financial.BankStatement, e error) {
	if !p.Allows("simulate") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		out = financial.BankStatement{To: lagosDate(f.now()).AddDate(0, 0, -1).Format(time.DateOnly), Lines: []financial.BankLine{}}
		last, e := readStatements(ctx, tx, " order by b.to_day desc limit 1", p.TenantID)
		if e != nil {
			return e
		}
		if len(last) == 1 {
			out.From, out.OpeningMinor = nextDay(last[0].To), last[0].Closing
		} else if e = tx.QueryRow(ctx, "select coalesce(least(min(day),$2::date),$2::date)::text from cufs.clearing_entries where tenant_id=$1 and mode='sandbox' and open", p.TenantID, out.To).Scan(&out.From); e != nil {
			return e
		}
		if out.From > out.To {
			return ErrNoNewDays
		}
		rows, e := tx.Query(ctx, "select day::text,amount_minor,reference,kind from cufs.clearing_entries where tenant_id=$1 and mode='sandbox' and open and day between $2 and $3 order by created_at,entry_id limit $4", p.TenantID, out.From, out.To, financial.MaxStatementLines+1)
		if e != nil {
			return e
		}
		if out.Lines, e = pgx.AppendRows(out.Lines, rows, pgx.RowToStructByPos[financial.BankLine]); e != nil {
			return e
		}
		if len(out.Lines) > financial.MaxStatementLines {
			return ErrTooManyEntries
		}
		out.ClosingMinor = out.OpeningMinor
		for _, l := range out.Lines {
			out.ClosingMinor += l.AmountMinor
		}
		return nil
	})
	return
}

// BankLine is one line of a statement with the ledger entries it stands for.
type BankLine struct {
	Line        int      `json:"line"`
	Day         string   `json:"day"`
	Amount      int64    `json:"amount_minor"`
	Reference   string   `json:"reference"`
	Description string   `json:"description"`
	EntryIDs    []string `json:"entry_ids"`
	How         *string  `json:"matched_how"` // reference, person or correction
	RequestID   *string  `json:"request_id"`  // a correction that waits for approval
}

// waitingFor is the correction that waits for the line named l.
const waitingFor = `(select q.id::text from cufs.ledger_requests q where (q.tenant_id,q.mode,q.statement_id,q.line)=(l.tenant_id,l.mode,l.statement_id,l.line) and q.state='approval_pending')`

func (f Financial) BankLines(ctx context.Context, p identity.Principal, id string, limit, offset int) (out []BankLine, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select lines from cufs.bank_statements where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id).Scan(&total); e != nil {
			if errors.Is(e, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return e
		}
		rows, e := tx.Query(ctx, `select l.line,l.day::text,l.amount_minor,l.reference,l.description,coalesce(m.ids,'{}'),m.how,`+waitingFor+` from cufs.bank_lines l
   left join lateral (select array_agg(m.entry_id::text order by m.entry_id) as ids,min(m.how) as how from cufs.bank_matches m where (m.tenant_id,m.mode,m.statement_id,m.line)=(l.tenant_id,l.mode,l.statement_id,l.line)) m on true
   where l.tenant_id=$1 and l.mode='sandbox' and l.statement_id=$2 order by l.line limit $3 offset $4`, p.TenantID, id, limit, offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]BankLine{}, rows, pgx.RowToStructByPos[BankLine])
		return e
	})
	return
}

// rest gives what is missing from the entries to the amount of the line. Neither the line nor an entry may be matched already.
func rest(ctx context.Context, tx pgx.Tx, tenant, statement string, line int, entries []string) (missing int64, e error) {
	var matched bool
	e = tx.QueryRow(ctx, `select l.amount_minor,exists(select 1 from cufs.bank_matches m where (m.tenant_id,m.mode,m.statement_id,m.line)=(l.tenant_id,l.mode,l.statement_id,l.line)) from cufs.bank_lines l
   where l.tenant_id=$1 and l.mode='sandbox' and l.statement_id=$2 and l.line=$3`, tenant, statement, line).Scan(&missing, &matched)
	if errors.Is(e, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if e != nil {
		return 0, e
	}
	var found int
	var sum int64
	var taken bool
	if e = tx.QueryRow(ctx, "select count(*),coalesce(sum(amount_minor),0)::bigint,coalesce(bool_or(matched),false) from cufs.clearing_entries where tenant_id=$1 and mode='sandbox' and entry_id=any($2::uuid[])", tenant, entries).Scan(&found, &sum, &taken); e != nil {
		return 0, e
	}
	if found != len(entries) {
		return 0, ErrNotFound
	}
	if matched || taken {
		return 0, ErrLineMatched
	}
	return missing - sum, nil
}

// notWaiting refuses a line for which a correction waits for approval.
func notWaiting(ctx context.Context, tx pgx.Tx, tenant, statement string, line int) error {
	var yes bool
	e := tx.QueryRow(ctx, "select exists(select 1 from cufs.ledger_requests where tenant_id=$1 and mode='sandbox' and statement_id=$2 and line=$3 and state='approval_pending')", tenant, statement, line).Scan(&yes)
	if e == nil && yes {
		e = ErrLineWaiting
	}
	return e
}
func (f Financial) match(ctx context.Context, tx pgx.Tx, p identity.Principal, statement string, line int, entries []string, how, reason string) error {
	if _, e := tx.Exec(ctx, "insert into cufs.bank_matches(tenant_id,mode,entry_id,statement_id,line,how,reason,matched_by) select $1,'sandbox',unnest($2::uuid[]),$3,$4,$5,$6,$7", p.TenantID, entries, statement, line, how, reason, Actor(p)); e != nil {
		return e
	}
	return f.foundSettlements(ctx, tx, p)
}

// MatchBankLine says by hand which entries a line stands for. The ledger stays as it is, so the amounts must be the same.
func (f Financial) MatchBankLine(ctx context.Context, p identity.Principal, statement string, line int, in financial.LineMatch) error {
	if !p.Allows("simulate") {
		return ErrForbidden
	}
	if in.Validate() != nil || in.Kind != "" {
		return ErrInvalid
	}
	return Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		missing, e := rest(ctx, tx, p.TenantID, statement, line, in.EntryIDs)
		if e != nil {
			return e
		}
		if e = notWaiting(ctx, tx, p.TenantID, statement, line); e != nil {
			return e
		}
		if missing != 0 {
			return ErrDifferentAmount
		}
		if e = f.match(ctx, tx, p, statement, line, in.EntryIDs, "person", in.Reason); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "bank_line.matched", statement)
	})
}

// CorrectBankLine asks to correct the ledger by what is missing from the entries, if any, to the amount of the line. Approved like
// every other ledger request, it is posted and matched with the line.
func (f Financial) CorrectBankLine(ctx context.Context, p identity.Principal, statement string, line int, in financial.LineMatch, key string) (LedgerRequest, bool, error) {
	if in.Validate() != nil || in.Kind == "" {
		return LedgerRequest{}, false, ErrInvalid
	}
	if in.EntryIDs == nil {
		in.EntryIDs = []string{}
	}
	return f.askLedger(ctx, p, financial.LedgerRequest{Kind: in.Kind, Reason: in.Reason}, &lineLink{statement, line, in.EntryIDs}, key)
}

// lineLink is the line of a statement that a ledger request corrects, and the entries that it completes.
type lineLink struct {
	Statement string
	Line      int
	Entries   []string
}

// correction gives the amount of a correction of a line.
func (l lineLink) correction(ctx context.Context, tx pgx.Tx, tenant, kind string) (int64, error) {
	missing, e := rest(ctx, tx, tenant, l.Statement, l.Line, l.Entries)
	switch in := financial.Moves[kind].Debit == financial.Clearing; {
	case e != nil:
		return 0, e
	case missing == 0:
		return 0, ErrInvalid // nothing to correct: match it
	case in != (missing > 0):
		return 0, ErrCorrectionTheOther
	case missing < 0:
		missing = -missing
	}
	if missing > financial.MaxAmountMinor {
		return 0, ErrInvalid
	}
	return missing, nil
}

// Difference is one thing that the bank and the ledger do not both say.
type Difference struct {
	// not_in_ledger: only the bank has it. wrong_amount: both have it, with another amount. seen_twice: the bank shows it a second
	// time. can_be_matched: the ledger has it by now; the next import matches it. not_at_bank: only the ledger has it.
	Kind        string  `json:"kind"`
	Day         string  `json:"day"`
	StatementID *string `json:"statement_id"`
	Line        *int    `json:"line"`
	EntryID     *string `json:"entry_id"`
	EntryKind   *string `json:"entry_kind"`
	Bank        *int64  `json:"bank_minor"`
	Ledger      *int64  `json:"ledger_minor"`
	Difference  int64   `json:"difference_minor"` // bank less ledger
	Reference   string  `json:"reference"`
	Description string  `json:"description"`
	RequestID   *string `json:"request_id"` // a correction that waits for approval
}

// BankComparison is the whole answer: bank - ledger = opening difference + the sum of all differences.
type BankComparison struct {
	Until   *string      `json:"until"` // the last day with a statement; null: there is none yet
	Bank    string       `json:"bank_minor"`
	Ledger  string       `json:"ledger_minor"`
	Opening string       `json:"opening_difference_minor"` // what was different before the first statement
	Items   []Difference `json:"items"`
	Total   int          `json:"total"`
	Limit   int          `json:"limit"`
	Offset  int          `json:"offset"`
}

// Lines that were not matched point to an entry with the same reference and direction, one that is still open if possible.
// ledger_minor is empty for an entry outside the days with statements: the balances do not count it either.
// The ledger is read once, and the lines are joined to the references in it: a search for each line would take too long.
const differences = `with cover as (select min(from_day) as f,max(to_day) as t from cufs.bank_statements where tenant_id=$1 and mode='sandbox'),
  entries as materialized (select e.* from cufs.clearing_entries e where e.tenant_id=$1 and e.mode='sandbox'),
  lines as materialized (select l.* from cufs.bank_lines l left join cufs.bank_matches m on (m.tenant_id,m.mode,m.statement_id,m.line)=(l.tenant_id,l.mode,l.statement_id,l.line) where l.tenant_id=$1 and l.mode='sandbox' and m.line is null),
  known as materialized (select e.entry_id,e.kind,e.amount_minor,e.created_at,e.matched,e.open,e.day between c.f and c.t as counted,r.ref from entries e cross join cover c cross join lateral (select distinct unnest(e.refs) as ref) r),
  firsts as (select distinct on (l.statement_id,l.line) l.*,k.entry_id,k.kind,k.matched,k.amount_minor as entry_minor,k.open and k.counted as counted from lines l
   left join known k on l.reference<>'' and k.ref=lower(l.reference) and sign(k.amount_minor)=sign(l.amount_minor) order by l.statement_id,l.line,k.matched,k.amount_minor<>l.amount_minor,k.created_at,k.entry_id),
  hits as materialized (select h.*,row_number() over (partition by h.entry_id order by h.day,h.statement_id,h.line) as n from firsts h),
  found as (select case when l.entry_id is null then 'not_in_ledger' when l.matched or l.n>1 then 'seen_twice' when l.amount_minor=l.entry_minor then 'can_be_matched' else 'wrong_amount' end as what,
    l.day,l.statement_id,l.line,l.entry_id,l.kind,l.amount_minor as bank,case when l.counted and l.n=1 then l.entry_minor end as ledger,l.reference,l.description,` + waitingFor + ` as request from hits l
   union all select 'not_at_bank',e.day,null,null,e.entry_id,e.kind,null,e.amount_minor,e.reference,'',
    (select q.id::text from cufs.ledger_requests q where (q.tenant_id,q.mode,q.reverses)=(e.tenant_id,e.mode,e.entry_id) and q.state='approval_pending')
    from entries e cross join cover c left join hits h on h.entry_id=e.entry_id and h.n=1 where e.open and e.day between c.f and c.t and h.entry_id is null) `

// CompareBank gives both balances up to the last statement and everything that explains why they are not the same, the oldest first.
func (f Financial) CompareBank(ctx context.Context, p identity.Principal, limit, offset int) (out BankComparison, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		out = BankComparison{Limit: limit, Offset: offset}
		var bank, first, before, ledger int64
		if e := tx.QueryRow(ctx, `select c.t::text,coalesce((select closing_minor from cufs.bank_statements where tenant_id=$1 and mode='sandbox' and to_day=c.t),0),coalesce((select opening_minor from cufs.bank_statements where tenant_id=$1 and mode='sandbox' and from_day=c.f),0),
    coalesce(sum(e.amount_minor) filter (where e.open and e.day<c.f),0)::bigint,coalesce(sum(e.amount_minor) filter (where e.matched or (e.open and e.day<=c.t)),0)::bigint
   from (select min(from_day) as f,max(to_day) as t from cufs.bank_statements where tenant_id=$1 and mode='sandbox') c left join cufs.clearing_entries e on e.tenant_id=$1 and e.mode='sandbox' group by c.f,c.t`, p.TenantID).Scan(&out.Until, &bank, &first, &before, &ledger); e != nil {
			return e
		}
		out.Bank, out.Ledger, out.Opening = kobo(bank), kobo(ledger), kobo(first-before)
		if e := tx.QueryRow(ctx, differences+"select count(*) from found", p.TenantID).Scan(&out.Total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, differences+`select what,day::text,statement_id::text,line,entry_id::text,kind,bank,ledger,coalesce(bank,0)-coalesce(ledger,0),reference,description,request from found
   order by day,statement_id nulls last,line,entry_id limit $2 offset $3`, p.TenantID, limit, offset)
		if e != nil {
			return e
		}
		out.Items, e = pgx.AppendRows([]Difference{}, rows, pgx.RowToStructByPos[Difference])
		return e
	})
	return
}
