package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

var (
	ErrCurrency        = errors.New("this currency is not approved")
	ErrAccountState    = errors.New("the account has another state")
	ErrAccountFrozen   = errors.New("the account is frozen")
	ErrAccountClosed   = errors.New("the account is not open")
	ErrAccountNotEmpty = errors.New("the account still has money, or a move that waits")
	ErrDoNotMix        = errors.New("these accounts do not go together")
	ErrAccountMissing  = errors.New("account not found")
	ErrCreditTwice     = errors.New("this credit was counted already")
)

// FinancialAccount is an account with what it has now. ID is its permanent CUFS Account ID. The balance is worked out from the ledger.
type FinancialAccount struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Currency    string          `json:"currency"`
	Decimals    int             `json:"decimals"`
	Name        string          `json:"name"`
	Reference   *string         `json:"reference"`
	Institution *string         `json:"institution"`
	Holds       *string         `json:"holds"`
	State       string          `json:"state"`
	Balance     string          `json:"balance_minor"`
	Available   string          `json:"available_minor"` // nothing while the account is not active
	Held        string          `json:"held_minor"`      // moves that wait for approval
	Waiting     json.RawMessage `json:"waiting"`         // the change that waits for approval
	CreatedBy   string          `json:"created_by"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

const financialAccounts = `select a.id::text,a.type,a.currency,c.decimals,a.name,a.reference,a.institution,a.holds,a.state,b.has::text,(case a.state when 'active' then b.has-b.held else 0 end)::text,b.held::text,
  (select jsonb_build_object('id',w.id,'kind',w.kind,'reason',w.reason,'created_by',w.maker,'created_at',w.created_at) from cufs.account_changes w where (w.tenant_id,w.mode,w.account_id)=(a.tenant_id,a.mode,a.id) and w.state='approval_pending'),
  a.created_by,a.created_at,a.updated_at from cufs.financial_accounts a join cufs.currencies c on c.code=a.currency
  cross join lateral (select cufs.account_balance(a.tenant_id,a.mode,a.id) as has,(select coalesce(sum(m.amount_minor),0)::bigint from cufs.account_moves m
   where (m.tenant_id,m.mode,m.from_account)=(a.tenant_id,a.mode,a.id) and m.state='approval_pending' and m.kind='transfer') as held) b where a.tenant_id=$1 and a.mode='sandbox'`

func readAccounts(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]FinancialAccount, error) {
	rows, e := tx.Query(ctx, financialAccounts+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]FinancialAccount{}, rows, pgx.RowToStructByPos[FinancialAccount])
}
func oneAccount(ctx context.Context, tx pgx.Tx, tenant, id string) (out FinancialAccount, e error) {
	if e = one(&out)(readAccounts(ctx, tx, " and a.id=$2", tenant, id)); errors.Is(e, ErrNotFound) {
		e = ErrAccountMissing
	}
	return
}

// Currencies lists every currency that is known, also the ones that are not approved.
func (f Financial) Currencies(ctx context.Context, p identity.Principal) (out []financial.Currency, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	rows, e := f.Pool.Query(ctx, "select code,name,decimals::integer,state from cufs.currencies order by case state when 'approved' then 1 when 'test' then 2 else 3 end,code")
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]financial.Currency{}, rows, pgx.RowToStructByPos[financial.Currency])
}

type AccountFilter struct {
	Type, State, Currency, Reference string
	Limit, Offset                    int
}

// Accounts lists them, the newest first. Empty filters match all.
func (f Financial) Accounts(ctx context.Context, p identity.Principal, in AccountFilter) (out []FinancialAccount, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	const where = " and ($2='' or a.type=$2) and ($3='' or a.state=$3) and ($4='' or a.currency=$4) and ($5='' or a.reference=$5)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.financial_accounts a where a.tenant_id=$1 and a.mode='sandbox'"+where, p.TenantID, in.Type, in.State, in.Currency, in.Reference).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readAccounts(ctx, tx, where+" order by a.created_at desc,a.id desc limit $6 offset $7", p.TenantID, in.Type, in.State, in.Currency, in.Reference, in.Limit, in.Offset)
		return e
	})
	return
}
func (f Financial) Account(ctx context.Context, p identity.Principal, id string) (out FinancialAccount, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		var e error
		out, e = oneAccount(ctx, tx, p.TenantID, id)
		return e
	})
	return
}

// AccountChange is an opening, freeze or closing of an account, with who asked for it and who decided.
type AccountChange struct {
	ID             string     `json:"id"`
	AccountID      string     `json:"account_id"`
	Kind           string     `json:"kind"`
	Reason         string     `json:"reason"`
	State          string     `json:"state"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	DecidedBy      *string    `json:"decided_by"` // nobody, when it needed no second person
	DecisionReason *string    `json:"decision_reason"`
	DecidedAt      *time.Time `json:"decided_at"`
}

func readAccountChanges(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]AccountChange, error) {
	rows, e := tx.Query(ctx, "select q.id::text,q.account_id::text,q.kind,q.reason,q.state,q.maker,q.created_at,q.checker,q.decision_reason,q.decided_at from cufs.account_changes q where q.tenant_id=$1 and q.mode='sandbox'"+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]AccountChange{}, rows, pgx.RowToStructByPos[AccountChange])
}

// AccountChanges lists them, the newest first: of one account, or of all.
func (f Financial) AccountChanges(ctx context.Context, p identity.Principal, account, state string, limit, offset int) (out []AccountChange, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	const where = " and ($2='' or q.account_id=nullif($2,'')::uuid) and ($3='' or q.state=$3)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.account_changes q where q.tenant_id=$1 and q.mode='sandbox'"+where, p.TenantID, account, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readAccountChanges(ctx, tx, where+" order by q.created_at desc,q.id desc limit $4 offset $5", p.TenantID, account, state, limit, offset)
		return e
	})
	return
}

// repeated looks for a request that this person or key made with the same Idempotency-Key. Column names are ours, never input.
func repeated(ctx context.Context, tx pgx.Tx, tenant, table, column, maker, key, hash string) (id string, e error) {
	var old string
	e = tx.QueryRow(ctx, "select "+column+"::text,request_hash from cufs."+table+" where tenant_id=$1 and mode='sandbox' and maker=$2 and request_key=$3", tenant, maker, key).Scan(&id, &old)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", nil
	}
	if e == nil && old != hash {
		e = ErrConflict
	}
	return id, e
}

// OpenAccount opens an account for a customer at once. One for the company's money, or for where money lies, waits for a second person.
func (f Financial) OpenAccount(ctx context.Context, p identity.Principal, in financial.NewAccount, key string) (out FinancialAccount, replay bool, e error) {
	// An app's server opens accounts for its customers, and no others.
	if !p.Allows("create") || (p.Role == identity.KeyRole && !financial.ForCustomers(in.Type)) {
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
		id, e := repeated(ctx, tx, p.TenantID, "account_changes", "account_id", Actor(p), key, hash)
		if e != nil {
			return e
		}
		if replay = id != ""; replay {
			out, e = oneAccount(ctx, tx, p.TenantID, id)
			return e
		}
		var usable bool
		if e = tx.QueryRow(ctx, "select exists(select 1 from cufs.currencies where code=$1 and state in ('approved','test'))", in.Currency).Scan(&usable); e != nil {
			return e
		}
		if !usable {
			return ErrCurrency
		}
		e = tx.QueryRow(ctx, `insert into cufs.financial_accounts(tenant_id,mode,type,currency,name,reference,institution,holds,created_by) values($1,'sandbox',$2,$3,$4,nullif($5,''),nullif($6,''),nullif($7,''),$8) returning id::text`,
			p.TenantID, in.Type, in.Currency, in.Name, in.Reference, in.Institution, in.Holds, Actor(p)).Scan(&id)
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		out, e = f.askChange(ctx, tx, p, FinancialAccount{ID: id, Type: in.Type}, "open", in.Reason, key, hash)
		return e
	})
	return
}

// askChange writes a change down, and makes it at once when it needs nobody else.
func (f Financial) askChange(ctx context.Context, tx pgx.Tx, p identity.Principal, a FinancialAccount, kind, reason, key, hash string) (out FinancialAccount, e error) {
	var state string
	if e = tx.QueryRow(ctx, `insert into cufs.account_changes(tenant_id,mode,account_id,kind,reason,maker,request_key,request_hash,state,decided_at)
    select $1,'sandbox',$2,$3,$4,$5,$6,$7,case when n then 'approval_pending' else 'approved' end,case when not n then now() end from (select cufs.change_needs_approval($8,$3) as n) x returning state`,
		p.TenantID, a.ID, kind, reason, Actor(p), key, hash, a.Type).Scan(&state); e != nil {
		return out, e
	}
	typ := "account." + kind + "_requested"
	if state == financial.Approved {
		if e = changeAccount(ctx, tx, p.TenantID, a.ID, kind, state); e != nil {
			return out, e
		}
		typ = accountEvent(kind)
	}
	if out, e = oneAccount(ctx, tx, p.TenantID, a.ID); e != nil {
		return out, e
	}
	return out, f.event(ctx, tx, p, typ, a.ID)
}
func accountEvent(kind string) string {
	return "account." + map[string]string{"open": "opened", "freeze": "frozen", "unfreeze": "unfrozen", "close": "closed"}[kind]
}

// changeAccount gives an account the state that was decided. An account gets its place in the ledger when it opens.
func changeAccount(ctx context.Context, tx pgx.Tx, tenant, id, kind, decision string) error {
	state := map[string]string{"open": financial.Active, "freeze": financial.Frozen, "unfreeze": financial.Active, "close": financial.Closed}[kind]
	if decision == financial.Rejected {
		if state = financial.Rejected; kind != "open" { // the account stays as it is
			return nil
		}
	}
	if kind == "open" && decision == financial.Approved {
		if _, e := tx.Exec(ctx, `insert into cufs.ledger_accounts(tenant_id,mode,code,currency,normal_side,account_id) select tenant_id,mode,'SIM_'||upper(type)||'_ACCOUNT',currency,case type when 'settlement' then 'debit' else 'credit' end,id
     from cufs.financial_accounts where tenant_id=$1 and mode='sandbox' and id=$2`, tenant, id); e != nil {
			return e
		}
	}
	_, e := tx.Exec(ctx, "update cufs.financial_accounts set state=$3,updated_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", tenant, id, state)
	return e
}

// fits says why a change is not possible now, if it is not.
func fits(ctx context.Context, tx pgx.Tx, tenant string, a FinancialAccount, kind string) error {
	want := map[string]string{"open": financial.ApprovalPending, "freeze": financial.Active, "unfreeze": financial.Frozen, "close": financial.Active}[kind]
	if a.State != want {
		if a.State == financial.Frozen {
			return ErrAccountFrozen
		}
		return ErrAccountState
	}
	if kind != "close" {
		return nil
	}
	var waiting bool
	if e := tx.QueryRow(ctx, "select exists(select 1 from cufs.account_moves where tenant_id=$1 and mode='sandbox' and $2::uuid in (from_account,to_account) and state='approval_pending')", tenant, a.ID).Scan(&waiting); e != nil {
		return e
	}
	if waiting || a.Balance != "0" {
		return ErrAccountNotEmpty
	}
	return nil
}

// ChangeAccount freezes an account at once, or closes one, or asks to let a frozen one go again. Whoever may ask or approve can
// freeze: stopping is never something to wait for.
func (f Financial) ChangeAccount(ctx context.Context, p identity.Principal, id, kind, reason, key string) (out FinancialAccount, replay bool, e error) {
	if !p.Allows("create") && !(kind == "freeze" && p.Allows("approve")) {
		return out, false, ErrForbidden
	}
	hash := fingerprint([]string{id, kind, reason})
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		a, e := oneAccount(ctx, tx, p.TenantID, id)
		if e != nil {
			return e
		}
		if p.Role == identity.KeyRole && !financial.ForCustomers(a.Type) {
			return ErrForbidden
		}
		old, e := repeated(ctx, tx, p.TenantID, "account_changes", "account_id", Actor(p), key, hash)
		if e != nil {
			return e
		}
		if replay = old != ""; replay {
			out = a
			return nil
		}
		if e = fits(ctx, tx, p.TenantID, a, kind); e != nil {
			return e
		}
		out, e = f.askChange(ctx, tx, p, a, kind, reason, key, hash)
		if isUnique(e) { // another change waits already
			e = ErrConflict
		}
		return e
	})
	return
}

// DecideAccountChange approves or rejects a change that waits.
func (f Financial) DecideAccountChange(ctx context.Context, p identity.Principal, id, decision, reason string) (out AccountChange, e error) {
	if !p.Allows("approve") {
		return out, ErrForbidden
	}
	if decision != financial.Approved && decision != financial.Rejected {
		return out, ErrConflict
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		read := func() error { return one(&out)(readAccountChanges(ctx, tx, " and q.id=$2", p.TenantID, id)) }
		if e := read(); e != nil {
			return e
		}
		if done, e := decided(p, out.CreatedBy, out.State, decision, reason, out.DecidedBy, out.DecisionReason); done || e != nil {
			return e
		}
		if decision == financial.Approved {
			a, e := oneAccount(ctx, tx, p.TenantID, out.AccountID)
			if e == nil {
				e = fits(ctx, tx, p.TenantID, a, out.Kind)
			}
			if e != nil {
				return e
			}
		}
		if e := decide(ctx, tx, p, "account_changes", id, decision, reason); e != nil {
			return e
		}
		if e := changeAccount(ctx, tx, p.TenantID, out.AccountID, out.Kind, decision); e != nil {
			return e
		}
		if e := read(); e != nil {
			return e
		}
		typ := "account." + out.Kind + "_rejected"
		if decision == financial.Approved {
			typ = accountEvent(out.Kind)
		}
		return f.event(ctx, tx, p, typ, out.AccountID)
	})
	return
}

// decided says whether the same person made the same decision before. Nobody but an owner decides on their own request.
func decided(p identity.Principal, maker, state, decision, reason string, checker, why *string) (bool, error) {
	if maker == Actor(p) && p.Role != "owner" {
		return false, ErrForbidden
	}
	if state == financial.ApprovalPending {
		return false, nil
	}
	if checker == nil || why == nil || (state == financial.Rejected) != (decision == financial.Rejected) || *checker != Actor(p) || *why != reason {
		return false, ErrConflict
	}
	return true, nil
}
func decide(ctx context.Context, tx pgx.Tx, p identity.Principal, table, id, state, reason string) error {
	_, e := tx.Exec(ctx, "update cufs."+table+" set state=$3,checker=$4,by_owner=$5,decision_reason=$6,decided_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, state, Actor(p), p.Role == "owner", reason)
	return e
}

// AccountMove is money that moved, or waits to move, between two accounts.
type AccountMove struct {
	ID             string     `json:"id"`
	Kind           string     `json:"kind"`
	From           string     `json:"from_account_id"`
	To             string     `json:"to_account_id"`
	Amount         int64      `json:"amount_minor"`
	Currency       string     `json:"currency"`
	Reference      *string    `json:"reference"`
	Reason         string     `json:"reason"`
	State          string     `json:"state"`
	EntryID        *string    `json:"entry_id"` // in the ledger
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	DecidedBy      *string    `json:"decided_by"`
	DecisionReason *string    `json:"decision_reason"`
	DecidedAt      *time.Time `json:"decided_at"`
}

func readMoves(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]AccountMove, error) {
	rows, e := tx.Query(ctx, `select m.id::text,m.kind,m.from_account::text,m.to_account::text,m.amount_minor,m.currency,m.reference,m.reason,m.state,(select p.id::text from cufs.postings p where (p.tenant_id,p.mode,p.move_id)=(m.tenant_id,m.mode,m.id)),
   m.maker,m.created_at,m.checker,m.decision_reason,m.decided_at from cufs.account_moves m where m.tenant_id=$1 and m.mode='sandbox'`+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]AccountMove{}, rows, pgx.RowToStructByPos[AccountMove])
}

// AccountMoves lists them, the newest first: of one account, or of all.
func (f Financial) AccountMoves(ctx context.Context, p identity.Principal, account, state string, limit, offset int) (out []AccountMove, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	const where = " and ($2='' or nullif($2,'')::uuid in (m.from_account,m.to_account)) and ($3='' or m.state=$3)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.account_moves m where m.tenant_id=$1 and m.mode='sandbox'"+where, p.TenantID, account, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readMoves(ctx, tx, where+" order by m.created_at desc,m.id desc limit $4 offset $5", p.TenantID, account, state, limit, offset)
		return e
	})
	return
}

// movable checks both accounts of a move, and gives the type of the one that receives. Money that really arrived is written down
// for a frozen account too. The balance is read only where money must be there: a settlement account has a long history.
func movable(ctx context.Context, tx pgx.Tx, tenant string, m AccountMove, waits bool) (toType string, e error) {
	type side struct {
		typ, currency, state string
		company              bool
	}
	read := func(id string) (a side, e error) {
		e = tx.QueryRow(ctx, "select type,currency,state,type='treasury' or coalesce(holds,'')='company' from cufs.financial_accounts where tenant_id=$1 and mode='sandbox' and id=$2", tenant, id).Scan(&a.typ, &a.currency, &a.state, &a.company)
		if errors.Is(e, pgx.ErrNoRows) {
			e = ErrAccountMissing
		}
		return
	}
	from, e := read(m.From)
	if e != nil {
		return "", e
	}
	to, e := read(m.To)
	if e != nil {
		return "", e
	}
	funding := m.Kind == "funding"
	if from.currency != m.Currency || to.currency != m.Currency || to.typ == financial.Settlement || funding != (from.typ == financial.Settlement) || from.company != to.company {
		return "", ErrDoNotMix
	}
	if e = usable(from.state); e != nil {
		return "", e
	}
	if e = usable(to.state); e != nil && !(funding && to.state == financial.Frozen) {
		return "", e
	}
	if funding {
		return to.typ, nil
	}
	a, e := oneAccount(ctx, tx, tenant, m.From)
	if e != nil {
		return "", e
	}
	var available int64
	if e = json.Unmarshal([]byte(a.Available), &available); e != nil {
		return "", e
	}
	if waits { // it holds its own money already
		available += m.Amount
	}
	if m.Amount > available {
		return "", ErrNotEnoughFunds
	}
	return to.typ, nil
}
func usable(state string) error {
	switch state {
	case financial.Active:
		return nil
	case financial.Frozen:
		return ErrAccountFrozen
	}
	return ErrAccountClosed
}

// MoveMoney moves money between two accounts inside the one ledger; no bank is involved. An app's server moves its customers'
// money at once, because the customer asked. A person of the team, and everything with treasury money, waits for a second person.
// A funding writes down money that arrived at an institution, which the sandbox operator plays.
func (f Financial) MoveMoney(ctx context.Context, p identity.Principal, in financial.NewMove, key string) (out AccountMove, replay bool, e error) {
	if in.Validate() != nil {
		return out, false, ErrInvalid
	}
	if (in.Kind == "funding" && !p.Allows("simulate")) || (in.Kind == "transfer" && !p.Allows("create")) {
		return out, false, ErrForbidden
	}
	app := p.Role == identity.KeyRole
	hash := fingerprint([]any{in.Kind, in})
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		id, e := repeated(ctx, tx, p.TenantID, "account_moves", "id", Actor(p), key, hash)
		if e != nil {
			return e
		}
		if replay = id != ""; replay {
			return one(&out)(readMoves(ctx, tx, " and m.id=$2", p.TenantID, id))
		}
		out = AccountMove{Kind: in.Kind, From: in.From, To: in.To, Amount: in.AmountMinor, Currency: in.Currency}
		toType, e := movable(ctx, tx, p.TenantID, out, false)
		if e != nil {
			return e
		}
		if app && !financial.ForCustomers(toType) {
			return ErrForbidden
		}
		e = tx.QueryRow(ctx, `insert into cufs.account_moves(tenant_id,mode,kind,from_account,to_account,amount_minor,currency,reference,reason,by_app,maker,request_key,request_hash,state,decided_at)
     select $1,'sandbox',$2,$3,$4,$5,$6,nullif($7,''),$8,$9,$10,$11,$12,case when n then 'approval_pending' else 'succeeded' end,case when not n then now() end from (select cufs.move_needs_approval($2,$13,$9) as n) x returning id::text,state`,
			p.TenantID, in.Kind, in.From, in.To, in.AmountMinor, in.Currency, in.Reference, in.Reason, app, Actor(p), key, hash, toType).Scan(&id, &out.State)
		if isUnique(e) {
			return ErrCreditTwice
		}
		if e != nil {
			return e
		}
		out.ID, out.CreatedBy = id, Actor(p)
		typ := "account_move.requested"
		if out.State == financial.Succeeded {
			typ = "account_move.succeeded"
			if e = postMove(ctx, tx, p.TenantID, out); e != nil {
				return e
			}
		}
		if e = one(&out)(readMoves(ctx, tx, " and m.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, typ, id)
	})
	return
}

// postMove writes the two lines of a move into the ledger.
func postMove(ctx context.Context, tx pgx.Tx, tenant string, m AccountMove) error {
	var posting, from, to string
	if e := tx.QueryRow(ctx, `select (select id::text from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and account_id=$2),(select id::text from cufs.ledger_accounts where tenant_id=$1 and mode='sandbox' and account_id=$3)`, tenant, m.From, m.To).Scan(&from, &to); e != nil {
		return e
	}
	if e := tx.QueryRow(ctx, "insert into cufs.postings(tenant_id,mode,kind,currency,move_id,created_by) values($1,'sandbox','account_'||$2,$3,$4,$5) returning id::text", tenant, m.Kind, m.Currency, m.ID, m.CreatedBy).Scan(&posting); e != nil {
		return e
	}
	return addLines(ctx, tx, tenant, posting, []line{{from, "debit", m.Amount}, {to, "credit", m.Amount}})
}

// DecideMove approves or rejects a move that waits. An approval moves the money at the same moment, if everything still fits.
func (f Financial) DecideMove(ctx context.Context, p identity.Principal, id, decision, reason string) (out AccountMove, e error) {
	if !p.Allows("approve") {
		return out, ErrForbidden
	}
	if decision != financial.Approved && decision != financial.Rejected {
		return out, ErrConflict
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := payoutLock(ctx, tx, p.TenantID); e != nil {
			return e
		}
		read := func() error { return one(&out)(readMoves(ctx, tx, " and m.id=$2", p.TenantID, id)) }
		if e := read(); e != nil {
			return e
		}
		if done, e := decided(p, out.CreatedBy, out.State, decision, reason, out.DecidedBy, out.DecisionReason); done || e != nil {
			return e
		}
		state := financial.Rejected
		if decision == financial.Approved {
			state = financial.Succeeded
			if _, e := movable(ctx, tx, p.TenantID, out, true); e != nil {
				return e
			}
		}
		if e := decide(ctx, tx, p, "account_moves", id, state, reason); e != nil {
			return e
		}
		if state == financial.Succeeded {
			if e := postMove(ctx, tx, p.TenantID, out); e != nil {
				return e
			}
		}
		if e := read(); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "account_move."+state, id)
	})
	return
}

// AccountPosition compares the money that institutions hold with what is owed from it.
type AccountPosition struct {
	Currency   string `json:"currency"`
	Money      string `json:"money"` // customer or company
	Held       string `json:"held_minor"`
	Owed       string `json:"owed_minor"`
	Difference string `json:"difference_minor"` // always zero; otherwise no period can be closed
}

func (f Financial) AccountPositions(ctx context.Context, p identity.Principal) (out []AccountPosition, e error) {
	if !p.Allows("read") {
		return nil, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "select currency,money,held_minor::text,owed_minor::text,(held_minor-owed_minor)::text from cufs.account_positions where tenant_id=$1 and mode='sandbox' order by currency,money desc", p.TenantID)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows([]AccountPosition{}, rows, pgx.RowToStructByPos[AccountPosition])
		return e
	})
	return
}
