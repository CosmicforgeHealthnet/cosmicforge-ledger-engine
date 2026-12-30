package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	ErrNotSplittable       = errors.New("payment cannot be split")
	ErrSharesExceedPayment = errors.New("shares exceed payment")
	ErrUseRefund           = errors.New("a payment goes back with a refund")
	ErrNotReversible       = errors.New("a reversal cannot be reversed")
	ErrAlreadyReversed     = errors.New("already reversed, or waiting for it")
	ErrCannotClose         = errors.New("nothing to close up to this day")
	ErrTooManyEntries      = errors.New("too many entries for one file")
)

// shared is what the shares of a payment took from the shop. The payment is the row named by alias, with its number in id.
func shared(alias, id string) string {
	return `(select coalesce(sum(case ml.side when 'debit' then ml.amount_minor else -ml.amount_minor end),0)::bigint from cufs.postings mp
   join cufs.posting_lines ml on (ml.tenant_id,ml.mode,ml.posting_id)=(mp.tenant_id,mp.mode,mp.id) join cufs.ledger_accounts ma on (ma.tenant_id,ma.mode,ma.id)=(ml.tenant_id,ml.mode,ml.account_id)
   where mp.tenant_id=` + alias + `.tenant_id and mp.mode=` + alias + `.mode and mp.payment_id=` + alias + `.` + id + ` and ma.code='SIM_MERCHANT_PAYABLE')`
}

// line is one line of a new posting.
type line struct {
	account, side string
	amount        int64
}

func opposite(side string) string {
	if side == "debit" {
		return "credit"
	}
	return "debit"
}

// ledgerAccount gives the ledger account of a code, and opens it the first time. Only a receiver's account has a recipient.
func ledgerAccount(ctx context.Context, tx pgx.Tx, tenant, code, recipient string) (id string, e error) {
	side := "credit"
	if code == financial.Clearing || code == financial.ProviderFees {
		side = "debit"
	}
	if _, e = tx.Exec(ctx, `insert into cufs.ledger_accounts(tenant_id,mode,code,currency,normal_side,recipient_id) values($1,'sandbox',$2,'NGN',$3,nullif($4,'')::uuid) on conflict do nothing`, tenant, code, side, recipient); e != nil {
		return "", e
	}
	e = tx.QueryRow(ctx, "select id::text from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and code=$2 and recipient_id is not distinct from nullif($3,'')::uuid", tenant, code, recipient).Scan(&id)
	return id, e
}
func addLines(ctx context.Context, tx pgx.Tx, tenant, posting string, lines []line) error {
	for i, l := range lines {
		if _, e := tx.Exec(ctx, "insert into cufs.posting_lines(tenant_id,mode,posting_id,line,account_id,side,amount_minor,currency) select $1,'sandbox',$2,$3,id,$5,$6,currency from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and id=$4", tenant, posting, i+1, l.account, l.side, l.amount); e != nil {
			return e
		}
	}
	return nil
}

// Aside is what an account other than the shop's own has: a receiver's shares, tax or the reserve.
type Aside struct{ total, pending, held int64 }

func (a Aside) available() int64 { return a.total - a.pending - a.held }

// aside works out what an account has. The share of a payment can be used from the same day as the payment itself.
func aside(ctx context.Context, tx pgx.Tx, tenant, account string, at time.Time) (a Aside, e error) {
	if e = tx.QueryRow(ctx, `select cufs.credit_of($1,'sandbox',$2),(select coalesce(sum(i.amount_minor),0)::bigint from cufs.intents i join cufs.ledger_accounts x on (x.tenant_id,x.mode,x.recipient_id)=(i.tenant_id,i.mode,i.recipient_id)
   where i.tenant_id=$1 and i.mode='sandbox' and x.id=$2 and i.from_shares and i.state in `+held+`)`, tenant, account).Scan(&a.total, &a.held); e != nil {
		return a, e
	}
	rows, e := tx.Query(ctx, "select "+confirmedOn+`,sum(case l.side when 'credit' then l.amount_minor else -l.amount_minor end)::bigint from cufs.ledger_lines l
   join cufs.journal j on (j.tenant_id,j.mode,j.intent_id)=(l.tenant_id,l.mode,l.split_payment) and j.entry='payment'
   where l.tenant_id=$1 and l.mode='sandbox' and l.account_id=$2 and j.created_at>$3::timestamptz-interval '5 days' group by 1`, tenant, account, at)
	if e != nil {
		return a, e
	}
	defer rows.Close()
	for rows.Next() {
		var day time.Time
		var n int64
		if e = rows.Scan(&day, &n); e != nil {
			return a, e
		}
		if AvailableOn(day).After(lagosDate(at)) {
			a.pending += max(0, n)
		}
	}
	return a, rows.Err()
}

// receiverHas gives what the shares of a recipient come to. Without any share yet that is nothing.
func receiverHas(ctx context.Context, tx pgx.Tx, tenant, recipient string, at time.Time) (Aside, error) {
	var id string
	e := tx.QueryRow(ctx, "select id::text from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and recipient_id=$2", tenant, recipient).Scan(&id)
	if errors.Is(e, pgx.ErrNoRows) {
		return Aside{}, nil
	}
	if e != nil {
		return Aside{}, e
	}
	return aside(ctx, tx, tenant, id, at)
}

// ReceiverBalance is what a recipient got from split payments and was not paid out yet. Total = available + pending + held.
type ReceiverBalance struct {
	RecipientID string `json:"recipient_id"`
	Currency    string `json:"currency"`
	Total       string `json:"total_minor"`
	Available   string `json:"available_minor"`
	Pending     string `json:"pending_minor"`
	Held        string `json:"held_minor"` // payouts that wait for approval or did not finish yet
}

func (f Financial) ReceiverBalance(ctx context.Context, p identity.Principal, id string) (out ReceiverBalance, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, e := oneRecipient(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		a, e := receiverHas(ctx, tx, p.TenantID, id, f.now())
		out = ReceiverBalance{RecipientID: id, Currency: "NGN", Total: kobo(a.total), Available: kobo(a.available()), Pending: kobo(a.pending), Held: kobo(a.held)}
		return e
	})
	return
}

// Split says how a part of a payment was shared out. What is left belongs to the shop.
type Split struct {
	ID        string          `json:"id"` // also the number of the ledger entry
	PaymentID string          `json:"payment_id"`
	Amount    int64           `json:"amount_minor"`
	Shares    json.RawMessage `json:"shares"`
	Reversed  bool            `json:"reversed"` // the shares went back to the shop
	CreatedBy string          `json:"created_by"`
	CreatedAt time.Time       `json:"created_at"`
}

const splits = `select p.id::text,p.payment_id::text,(select sum(l.amount_minor)::bigint from cufs.posting_lines l where (l.tenant_id,l.mode,l.posting_id)=(p.tenant_id,p.mode,p.id) and l.side='credit'),
  (select jsonb_agg(jsonb_strip_nulls(jsonb_build_object('to',case a.code when 'SIM_RECEIVER_PAYABLE' then 'recipient' when 'SIM_TAX_PAYABLE' then 'tax' else 'reserve' end,'recipient_id',a.recipient_id,
    'recipient_reference',r.reference,'account_name',r.holder,'amount_minor',l.amount_minor)) order by l.line) from cufs.posting_lines l join cufs.ledger_accounts a on (a.tenant_id,a.mode,a.id)=(l.tenant_id,l.mode,l.account_id)
    left join cufs.recipients r on (r.tenant_id,r.mode,r.id)=(a.tenant_id,a.mode,a.recipient_id) where (l.tenant_id,l.mode,l.posting_id)=(p.tenant_id,p.mode,p.id) and l.side='credit'),
  exists(select 1 from cufs.postings v where (v.tenant_id,v.mode,v.reverses)=(p.tenant_id,p.mode,p.id)),p.created_by,p.created_at from cufs.postings p where p.tenant_id=$1 and p.mode='sandbox' and p.kind='split'`

func readSplits(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Split, error) {
	rows, e := tx.Query(ctx, splits+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]Split{}, rows, pgx.RowToStructByPos[Split])
}

// Splits lists the splits of a payment, the oldest first.
func (f Financial) Splits(ctx context.Context, p identity.Principal, payment string) (out []Split, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, e := get(ctx, tx, p.TenantID, payment, false); e != nil {
			return e
		}
		var e error
		out, e = readSplits(ctx, tx, " and p.payment_id=$2 order by p.created_at,p.id", p.TenantID, payment)
		return e
	})
	return
}
func fingerprint(v any) string {
	data, _ := json.Marshal(v)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// SplitPayment gives parts of a confirmed payment to receivers, tax or the reserve. It only moves what is owed: a payout
// to a receiver is asked for, and approved, like every other one. The same key and request again give the same split.
func (f Financial) SplitPayment(ctx context.Context, p identity.Principal, payment string, shares []financial.Share, key string) (out Split, replay bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	total, e := financial.CheckShares(shares)
	if e != nil {
		return out, false, ErrInvalid
	}
	hash := fingerprint(struct {
		Payment string
		Shares  []financial.Share
	}{payment, shares})
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// After the lock, a request with the same key that ran at the same time can be seen.
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var id, old string
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.postings where tenant_id=$1 and mode='sandbox' and created_by=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return one(&out)(readSplits(ctx, tx, " and p.id=$2", p.TenantID, id))
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if id, e = f.share(ctx, tx, p.TenantID, Actor(p), payment, shares, total, key, hash); e != nil {
			return e
		}
		if e = one(&out)(readSplits(ctx, tx, " and p.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "payment.split", payment)
	})
	return
}

// share posts a split that actor asked for. The caller holds the payoutLock.
func (f Financial) share(ctx context.Context, tx pgx.Tx, tenant, actor, payment string, shares []financial.Share, total int64, key, hash string) (id string, e error) {
	pay, e := get(ctx, tx, tenant, payment, true)
	if e != nil {
		return "", e
	}
	if pay.Kind != "payment" || pay.State != "sandbox_confirmed" {
		return "", ErrNotSplittable
	}
	used, e := reserved(ctx, tx, tenant, payment)
	if e != nil {
		return "", e
	}
	if total > pay.AmountMinor-pay.FeeMinor-pay.SharedMinor-used {
		return "", ErrSharesExceedPayment
	}
	// What is on its way can be shared already: the shares are on their way just as long.
	_, available, e := balance(ctx, tx, tenant, f.now())
	if e != nil {
		return "", e
	}
	if pay.SettlesOn > lagosDate(f.now()).Format(time.DateOnly) {
		m, e := money(ctx, tx, tenant)
		if e != nil {
			return "", e
		}
		available = m.total - m.held()
	}
	if total > available {
		return "", ErrNotEnoughFunds
	}
	shop, e := ledgerAccount(ctx, tx, tenant, financial.Merchant, "")
	if e != nil {
		return "", e
	}
	lines := []line{{shop, "debit", total}}
	for _, s := range shares {
		code := map[string]string{"recipient": financial.Receiver, "tax": financial.Tax, "reserve": financial.Reserve}[s.To]
		if s.RecipientID != "" {
			if e = activeRecipient(ctx, tx, tenant, s.RecipientID); e != nil {
				return "", e
			}
		}
		to, e := ledgerAccount(ctx, tx, tenant, code, s.RecipientID)
		if e != nil {
			return "", e
		}
		lines = append(lines, line{to, "credit", s.AmountMinor})
	}
	if e = tx.QueryRow(ctx, "insert into cufs.postings(tenant_id,mode,kind,currency,payment_id,created_by,request_key,request_hash) values($1,'sandbox','split',$2,$3,$4,$5,$6) returning id::text",
		tenant, "NGN", payment, actor, key, hash).Scan(&id); e != nil {
		return "", e
	}
	return id, addLines(ctx, tx, tenant, id, lines)
}

// one takes the only row of a query.
func one[T any](to *T) func([]T, error) error {
	return func(rows []T, e error) error {
		if e == nil && len(rows) != 1 {
			e = ErrNotFound
		}
		if e == nil {
			*to = rows[0]
		}
		return e
	}
}

// LedgerRequest is a correction or a move of money between accounts, which somebody approves or rejects.
type LedgerRequest struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	EntryID        *string    `json:"entry_id"` // the entry that a reversal corrects
	Amount         int64      `json:"amount_minor"`
	Currency       string     `json:"currency"`
	Reason         string     `json:"reason"`
	State          string     `json:"state"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	DecisionReason *string    `json:"decision_reason"`
	DecidedAt      *time.Time `json:"decided_at"`
	PostingID      *string    `json:"posting_id"`   // the entry that carried it out
	StatementID    *string    `json:"statement_id"` // the bank statement whose line it corrects
	Line           *int       `json:"line"`
	EntryIDs       []string   `json:"entry_ids"` // the entries that it completes to the amount of that line
}

const ledgerRequests = `select q.id::text,q.kind,q.reverses::text,q.amount_minor,q.currency,q.reason,q.state,q.maker,q.created_at,q.decision_reason,q.decided_at,
  (select p.id::text from cufs.postings p where (p.tenant_id,p.mode,p.request_id)=(q.tenant_id,q.mode,q.id)),
  q.statement_id::text,q.line,coalesce(q.entry_ids::text[],'{}') from cufs.ledger_requests q where q.tenant_id=$1 and q.mode='sandbox'`

func readLedgerRequests(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]LedgerRequest, error) {
	rows, e := tx.Query(ctx, ledgerRequests+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]LedgerRequest{}, rows, pgx.RowToStructByPos[LedgerRequest])
}

// LedgerRequests lists them, the newest first. An empty state matches all.
func (f Financial) LedgerRequests(ctx context.Context, p identity.Principal, state string, limit, offset int) (out []LedgerRequest, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.ledger_requests q where q.tenant_id=$1 and q.mode='sandbox' and ($2='' or q.state=$2)", p.TenantID, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readLedgerRequests(ctx, tx, " and ($2='' or q.state=$2) order by q.created_at desc,q.id desc limit $3 offset $4", p.TenantID, state, limit, offset)
		return e
	})
	return
}

// mirror gives the lines that undo an entry, and the payment whose shares it changes.
func mirror(ctx context.Context, tx pgx.Tx, tenant, entry string) (lines []line, payment *string, fromShop bool, e error) {
	rows, e := tx.Query(ctx, "select kind,account_id::text,side,amount_minor,split_payment::text from cufs.ledger_lines where tenant_id=$1 and mode='sandbox' and entry_id=$2 order by line", tenant, entry)
	if e != nil {
		return nil, nil, false, e
	}
	defer rows.Close()
	var kind string
	for rows.Next() {
		var l line
		if e = rows.Scan(&kind, &l.account, &l.side, &l.amount, &payment); e != nil {
			return nil, nil, false, e
		}
		l.side = opposite(l.side)
		lines = append(lines, l)
	}
	switch e = rows.Err(); {
	case e != nil:
	case len(lines) == 0:
		e = ErrNotFound
	case kind == "payment":
		e = ErrUseRefund
	case kind == financial.Reversal:
		e = ErrNotReversible
	}
	return lines, payment, kind == "split" || kind == "move" || kind == "account_transfer", e
}

// covered checks that every account that a posting takes money from has enough that can be used. Clearing and the
// accounts of income and costs are not somebody's money, so they are not checked.
func (f Financial) covered(ctx context.Context, tx pgx.Tx, tenant string, lines []line, splitPayment *string) error {
	pending := false // the shares of a payment that is on its way can go back before they can be used
	if splitPayment != nil {
		pay, e := get(ctx, tx, tenant, *splitPayment, false)
		if e != nil {
			return e
		}
		pending = pay.SettlesOn > lagosDate(f.now()).Format(time.DateOnly)
	}
	for _, l := range lines {
		var code string
		var account *string
		if e := tx.QueryRow(ctx, "select code,account_id::text from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and id=$2", tenant, l.account).Scan(&code, &account); e != nil {
			return e
		}
		if account != nil { // a frozen or closed account stays as it is, on both sides
			a, e := oneAccount(ctx, tx, tenant, *account)
			if e == nil {
				e = usable(a.State)
			}
			if e != nil {
				return e
			}
			if l.side == "debit" && a.Type != financial.Settlement {
				var has int64
				if e = json.Unmarshal([]byte(a.Available), &has); e != nil {
					return e
				}
				if l.amount > has {
					return ErrNotEnoughFunds
				}
			}
			continue
		}
		if l.side != "debit" {
			continue
		}
		var has int64
		switch code {
		case financial.Merchant:
			_, available, e := balance(ctx, tx, tenant, f.now())
			if e != nil {
				return e
			}
			has = available
		case financial.Receiver, financial.Tax, financial.Reserve, financial.Unexplained:
			a, e := aside(ctx, tx, tenant, l.account, f.now())
			if e != nil {
				return e
			}
			if has = a.available(); pending {
				has += a.pending
			}
		default:
			continue
		}
		if l.amount > has {
			return ErrNotEnoughFunds
		}
	}
	return nil
}

// plan gives the lines of a request.
func plan(ctx context.Context, tx pgx.Tx, tenant, kind, entry string, amount int64) (lines []line, payment *string, own bool, e error) {
	if kind == financial.Reversal {
		return mirror(ctx, tx, tenant, entry)
	}
	m := financial.Moves[kind]
	from, e := ledgerAccount(ctx, tx, tenant, m.Debit, "")
	if e != nil {
		return nil, nil, false, e
	}
	to, e := ledgerAccount(ctx, tx, tenant, m.Credit, "")
	return []line{{from, "debit", amount}, {to, "credit", amount}}, nil, !m.Operator, e
}

// RequestLedgerChange asks for a correction or a move. Undoing what the shop did itself (a split or a move) is asked for by
// whoever may ask for payouts; what the provider, bank or CosmicForge Pay did, only by who plays them in the sandbox.
func (f Financial) RequestLedgerChange(ctx context.Context, p identity.Principal, in financial.LedgerRequest, key string) (out LedgerRequest, replay bool, e error) {
	if in.Validate() != nil {
		return out, false, ErrInvalid
	}
	return f.askLedger(ctx, p, in, nil, key)
}

// askLedger writes a request down. For a line of a bank statement, the line says the amount.
func (f Financial) askLedger(ctx context.Context, p identity.Principal, in financial.LedgerRequest, of *lineLink, key string) (out LedgerRequest, replay bool, e error) {
	// A shop's server never corrects the books: that is for people.
	if p.Role == identity.KeyRole || (!p.Allows("create") && !p.Allows("simulate")) {
		return out, false, ErrForbidden
	}
	hash := fingerprint(in)
	if of != nil {
		hash = fingerprint([]any{in, of})
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var id, old string
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.ledger_requests where tenant_id=$1 and mode='sandbox' and maker=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return one(&out)(readLedgerRequests(ctx, tx, " and q.id=$2", p.TenantID, id))
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if of != nil {
			if in.AmountMinor, e = of.correction(ctx, tx, p.TenantID, in.Kind); e != nil {
				return e
			}
			if e = notWaiting(ctx, tx, p.TenantID, of.Statement, of.Line); e != nil {
				return e
			}
		} else {
			of = &lineLink{}
		}
		lines, payment, own, e := plan(ctx, tx, p.TenantID, in.Kind, in.EntryID, in.AmountMinor)
		if e != nil {
			return e
		}
		if (own && !p.Allows("create")) || (!own && !p.Allows("simulate")) {
			return ErrForbidden
		}
		if in.Kind == financial.Reversal {
			var waiting bool
			if e = tx.QueryRow(ctx, "select exists(select 1 from cufs.ledger_requests where tenant_id=$1 and mode='sandbox' and reverses=$2 and state<>'rejected')", p.TenantID, in.EntryID).Scan(&waiting); e != nil {
				return e
			}
			if waiting {
				return ErrAlreadyReversed
			}
		}
		if e = f.covered(ctx, tx, p.TenantID, lines, payment); e != nil {
			return e
		}
		var amount int64
		for _, l := range lines {
			if l.side == "debit" {
				amount += l.amount
			}
		}
		if e = tx.QueryRow(ctx, "insert into cufs.ledger_requests(tenant_id,mode,kind,reverses,amount_minor,reason,maker,request_key,request_hash,statement_id,line,entry_ids,currency) select $1,'sandbox',$2,nullif($3,'')::uuid,$4,$5,$6,$7,$8,nullif($9,'')::uuid,nullif($10,0),$11::uuid[],currency from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and id=$12 returning id::text",
			p.TenantID, in.Kind, in.EntryID, amount, in.Reason, Actor(p), key, hash, of.Statement, of.Line, of.Entries, lines[0].account).Scan(&id); e != nil {
			return e
		}
		if e = one(&out)(readLedgerRequests(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "ledger.requested", id)
	})
	return
}

// DecideLedgerChange approves or rejects a request. An approval changes the ledger at the same moment, if the money is still there.
func (f Financial) DecideLedgerChange(ctx context.Context, p identity.Principal, id, decision, reason string) (out LedgerRequest, e error) {
	if !p.Allows("approve") {
		return out, ErrForbidden
	}
	if decision != "approved" && decision != "rejected" {
		return out, ErrConflict
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// The lock comes first, as everywhere else that takes money.
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		var q LedgerRequest
		if e := one(&q)(readLedgerRequests(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		owner := p.Role == "owner"
		if q.CreatedBy == Actor(p) && !owner {
			return ErrForbidden
		}
		if q.State != financial.ApprovalPending {
			var same bool
			if e := tx.QueryRow(ctx, "select state=$3 and checker=$4 and decision_reason=$5 from cufs.ledger_requests where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			out = q
			return nil
		}
		if _, e := tx.Exec(ctx, "update cufs.ledger_requests set state=$3,checker=$4,by_owner=$5,decision_reason=$6,decided_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), owner, reason); e != nil {
			return e
		}
		if decision == "approved" {
			kind, entry := "move", ""
			if q.Kind == financial.Reversal {
				kind, entry = financial.Reversal, *q.EntryID
			}
			if q.StatementID != nil { // the line or its entries may have been matched meanwhile
				of := lineLink{*q.StatementID, *q.Line, q.EntryIDs}
				if _, e := of.correction(ctx, tx, p.TenantID, q.Kind); e != nil {
					return e
				}
			}
			lines, payment, _, e := plan(ctx, tx, p.TenantID, q.Kind, entry, q.Amount)
			if e != nil {
				return e
			}
			if e = f.covered(ctx, tx, p.TenantID, lines, payment); e != nil {
				return e
			}
			var posting string
			if e = tx.QueryRow(ctx, "insert into cufs.postings(tenant_id,mode,kind,payment_id,request_id,reverses,created_by,currency) values($1,'sandbox',$2,$3,$4,nullif($5,'')::uuid,$6,$7) returning id::text",
				p.TenantID, kind, payment, id, entry, q.CreatedBy, q.Currency).Scan(&posting); e != nil {
				return e
			}
			if e = addLines(ctx, tx, p.TenantID, posting, lines); e != nil {
				return e
			}
			if q.StatementID != nil {
				if e = f.match(ctx, tx, p, *q.StatementID, *q.Line, append(q.EntryIDs, posting), "correction", q.Reason); e != nil {
					return e
				}
			}
		}
		if e := one(&out)(readLedgerRequests(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "ledger."+decision, id)
	})
	return
}
