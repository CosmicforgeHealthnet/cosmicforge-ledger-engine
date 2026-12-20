package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// MaxBankAccounts is how many accounts a shop can have, rejected ones aside.
const MaxBankAccounts = 10

var (
	ErrBankAccountExists   = errors.New("bank account exists")
	ErrTooManyBankAccounts = errors.New("too many bank accounts")
	ErrBankRequestOpen     = errors.New("another change waits for approval")
)

// BankAccount can receive settlements once it is approved. One approved account is the default.
type BankAccount struct {
	ID        string     `json:"id"`
	Bank      string     `json:"bank"`
	Holder    string     `json:"account_name"`
	Last4     string     `json:"last4"`
	Currency  string     `json:"currency"`
	State     string     `json:"state"` // in_review or approved
	Default   bool       `json:"default"`
	RequestID string     `json:"request_id"` // the request that added it
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at"`
}

// BankRequest asks to add an account, or to make an approved one the default.
type BankRequest struct {
	ID        string     `json:"id"`
	AccountID string     `json:"account_id"`
	Bank      string     `json:"bank"`
	Last4     string     `json:"last4"`
	Kind      string     `json:"kind"`  // add or default
	State     string     `json:"state"` // in_review, approved or rejected
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at"`
	Reason    string     `json:"decision_reason"`
}
type Banking struct {
	Accounts []BankAccount `json:"accounts"` // the default first; without rejected ones
	Requests []BankRequest `json:"requests"` // open ones first, then the newest; at most 50
}

const bankRequest = `select q.id::text,q.account_id::text,a.bank,a.last4,q.kind,q.state,q.maker,q.created_at,q.decided_at,coalesce(q.reason,'')
  from cufs.bank_requests q join cufs.bank_accounts a on (a.tenant_id,a.mode,a.id)=(q.tenant_id,q.mode,q.account_id) where q.tenant_id=$1 and q.mode='sandbox'`

func (f Financial) Banking(ctx context.Context, p identity.Principal) (out Banking, e error) {
	out = Banking{Accounts: []BankAccount{}, Requests: []BankRequest{}}
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select a.id::text,a.bank,a.holder,a.last4,a.currency,a.state,a.is_default,q.id::text,a.created_at,q.decided_at
   from cufs.bank_accounts a join cufs.bank_requests q on (q.tenant_id,q.mode,q.account_id)=(a.tenant_id,a.mode,a.id) and q.kind='add'
   where a.tenant_id=$1 and a.mode='sandbox' and a.state<>'rejected' order by a.is_default desc,a.created_at,a.id`, p.TenantID)
		if e != nil {
			return e
		}
		if out.Accounts, e = pgx.AppendRows(out.Accounts, rows, pgx.RowToStructByPos[BankAccount]); e != nil {
			return e
		}
		if rows, e = tx.Query(ctx, bankRequest+" order by q.state='in_review' desc,q.created_at desc,q.id desc limit 50", p.TenantID); e != nil {
			return e
		}
		out.Requests, e = pgx.AppendRows(out.Requests, rows, pgx.RowToStructByPos[BankRequest])
		return e
	})
	return
}

// bankChange runs a change of the shop's bank accounts. Changes of one shop take turns, so that two
// approvals at the same moment cannot both choose the default.
func (f Financial) bankChange(ctx context.Context, p identity.Principal, action string, change func(pgx.Tx) (id, event string, e error)) (out BankRequest, e error) {
	if !p.Allows(action) {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtextextended($1,14))", p.TenantID); e != nil {
			return e
		}
		id, event, e := change(tx)
		if e != nil {
			return e
		}
		rows, e := tx.Query(ctx, bankRequest+" and q.id=$2", p.TenantID, id)
		if e != nil {
			return e
		}
		if out, e = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[BankRequest]); e != nil || event == "" {
			return e
		}
		return f.event(ctx, tx, p, "bank."+event, id)
	})
	return
}
func askBank(ctx context.Context, tx pgx.Tx, p identity.Principal, account, kind string) (id string, e error) {
	e = tx.QueryRow(ctx, "insert into cufs.bank_requests(tenant_id,mode,account_id,kind,maker) values($1,'sandbox',$2,$3,$4) returning id::text", p.TenantID, account, kind, Actor(p)).Scan(&id)
	if isUnique(e) {
		e = ErrBankRequestOpen
	}
	return id, e
}

// AddBankAccount asks for a new account. Callers pass only the last four digits of its number.
func (f Financial) AddBankAccount(ctx context.Context, p identity.Principal, bank, holder, last4 string) (BankRequest, error) {
	return f.bankChange(ctx, p, "create", func(tx pgx.Tx) (string, string, error) {
		var known int
		if e := tx.QueryRow(ctx, "select count(*) from cufs.bank_accounts where tenant_id=$1 and mode='sandbox' and state<>'rejected'", p.TenantID).Scan(&known); e != nil {
			return "", "", e
		}
		if known >= MaxBankAccounts {
			return "", "", ErrTooManyBankAccounts
		}
		var account string
		e := tx.QueryRow(ctx, "insert into cufs.bank_accounts(tenant_id,mode,bank,holder,last4) values($1,'sandbox',$2,$3,$4) returning id::text", p.TenantID, bank, holder, last4).Scan(&account)
		if isUnique(e) {
			e = ErrBankAccountExists
		}
		if e != nil {
			return "", "", e
		}
		id, e := askBank(ctx, tx, p, account, "add")
		return id, "requested", e
	})
}

// RequestDefault asks to receive settlements in another approved account.
func (f Financial) RequestDefault(ctx context.Context, p identity.Principal, account string) (BankRequest, error) {
	return f.bankChange(ctx, p, "create", func(tx pgx.Tx) (string, string, error) {
		var state string
		var current bool
		e := tx.QueryRow(ctx, "select state,is_default from cufs.bank_accounts where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, account).Scan(&state, &current)
		if errors.Is(e, pgx.ErrNoRows) {
			e = ErrNotFound
		} else if e == nil && (state != "approved" || current) {
			e = ErrConflict
		}
		if e != nil {
			return "", "", e
		}
		id, e := askBank(ctx, tx, p, account, "default")
		return id, "requested", e
	})
}

// DecideBank approves or rejects a request. The first approved account of a shop becomes its default.
func (f Financial) DecideBank(ctx context.Context, p identity.Principal, id, decision, reason string) (BankRequest, error) {
	return f.bankChange(ctx, p, "approve", func(tx pgx.Tx) (string, string, error) {
		if decision != "approved" && decision != "rejected" {
			return "", "", ErrConflict
		}
		var account, kind, state, maker, checker, said string
		e := tx.QueryRow(ctx, "select account_id::text,kind,state,maker,coalesce(checker,''),coalesce(reason,'') from cufs.bank_requests where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id).
			Scan(&account, &kind, &state, &maker, &checker, &said)
		if errors.Is(e, pgx.ErrNoRows) {
			e = ErrNotFound
		}
		if e != nil {
			return "", "", e
		}
		owner := p.Role == "owner"
		if maker == Actor(p) && !owner {
			return "", "", ErrForbidden
		}
		if state == decision && checker == Actor(p) && said == reason {
			return id, "", nil // the same answer again
		}
		if state != "in_review" {
			return "", "", ErrConflict
		}
		if _, e = tx.Exec(ctx, "update cufs.bank_requests set state=$3,checker=$4,by_owner=$5,reason=$6,decided_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), owner, reason); e != nil {
			return "", "", e
		}
		if kind == "add" {
			_, e = tx.Exec(ctx, `update cufs.bank_accounts set state=$3,is_default=$3='approved' and not exists(select 1 from cufs.bank_accounts d where d.tenant_id=$1 and d.mode='sandbox' and d.is_default)
     where tenant_id=$1 and mode='sandbox' and id=$2`, p.TenantID, account, decision)
		} else if decision == "approved" {
			if _, e = tx.Exec(ctx, "update cufs.bank_accounts set is_default=false where tenant_id=$1 and mode='sandbox' and is_default", p.TenantID); e == nil {
				_, e = tx.Exec(ctx, "update cufs.bank_accounts set is_default=true where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, account)
			}
		}
		return id, decision, e
	})
}
