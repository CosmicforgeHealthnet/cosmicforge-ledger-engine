package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// MaxRecipients is how many active recipients a shop can have.
const MaxRecipients = 5000

var (
	ErrReferenceInUse    = errors.New("another active recipient has this reference")
	ErrTooManyRecipients = errors.New("too many recipients")
	ErrRecipientNotFound = errors.New("recipient not found")
	ErrRecipientDisabled = errors.New("recipient disabled")
)

// Recipient is somebody a shop will pay out to. Of the account number only the last four digits are kept.
type Recipient struct {
	ID         string     `json:"id"`
	BankCode   string     `json:"bank_code"`
	Bank       string     `json:"bank"`
	Holder     string     `json:"account_name"`
	Last4      string     `json:"last4"`
	Currency   string     `json:"currency"`
	Reference  *string    `json:"reference"`
	SubjectRef *string    `json:"subject_ref"` // the shop's own number for the person
	State      string     `json:"state"`       // active or disabled
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	DisabledAt *time.Time `json:"disabled_at"`
}

// NewRecipient is what the shop gives. Holder is the name the sandbox account check found.
type NewRecipient struct {
	Bank       banks.Bank
	Holder     string
	Last4      string
	Reference  string
	SubjectRef string
}

const recipientColumns = `select id::text,bank_code,bank,holder,last4,currency,reference,subject_ref,state,created_by,created_at,disabled_at from cufs.recipients
 where tenant_id=$1 and mode='sandbox'`

func oneRecipient(ctx context.Context, tx pgx.Tx, tenant, id string) (Recipient, error) {
	rows, e := tx.Query(ctx, recipientColumns+" and id=$2", tenant, id)
	if e != nil {
		return Recipient{}, e
	}
	out, e := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Recipient])
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return out, e
}

// CreateRecipient adds a recipient. Asked again with the reference of an active recipient and the same
// account, it gives that one back, so a shop can repeat the call safely; existed then says so. One that did
// not say whose it is can be told that way, once.
func (f Financial) CreateRecipient(ctx context.Context, p identity.Principal, in NewRecipient) (out Recipient, existed bool, e error) {
	if !p.Allows("create") {
		return out, false, ErrForbidden
	}
	var reference, subject *string
	if in.Reference != "" {
		reference = &in.Reference
	}
	if in.SubjectRef != "" {
		subject = &in.SubjectRef
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		// Additions of one shop take turns, so that the count and the reference stay right.
		if _, e := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtextextended($1,22))", p.TenantID); e != nil {
			return e
		}
		if reference != nil {
			var id, code, last4, holder string
			var whose *string
			e := tx.QueryRow(ctx, "select id::text,bank_code,last4,holder,subject_ref from cufs.recipients where tenant_id=$1 and mode='sandbox' and reference=$2 and state='active'", p.TenantID, *reference).
				Scan(&id, &code, &last4, &holder, &whose)
			if e == nil {
				if code != in.Bank.Code || last4 != in.Last4 || holder != in.Holder || (subject != nil && whose != nil && *whose != *subject) {
					return ErrReferenceInUse
				}
				existed = true
				told := subject != nil && whose == nil
				if told {
					if _, e = tx.Exec(ctx, "update cufs.recipients set subject_ref=$3 where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, *subject); e != nil {
						return e
					}
				}
				if out, e = oneRecipient(ctx, tx, p.TenantID, id); e != nil || !told {
					return e
				}
				return f.event(ctx, tx, p, "recipient.person_set", id)
			}
			if !errors.Is(e, pgx.ErrNoRows) {
				return e
			}
		}
		var active int
		if e := tx.QueryRow(ctx, "select count(*) from cufs.recipients where tenant_id=$1 and mode='sandbox' and state='active'", p.TenantID).Scan(&active); e != nil {
			return e
		}
		if active >= MaxRecipients {
			return ErrTooManyRecipients
		}
		var id string
		if e := tx.QueryRow(ctx, "insert into cufs.recipients(tenant_id,mode,bank_code,bank,holder,last4,reference,subject_ref,created_by) values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8) returning id::text",
			p.TenantID, in.Bank.Code, in.Bank.Name, in.Holder, in.Last4, reference, subject, Actor(p)).Scan(&id); e != nil {
			return e
		}
		if out, e = oneRecipient(ctx, tx, p.TenantID, id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "recipient.created", id)
	})
	return
}

// RecipientFilter narrows the list. Empty values match everything.
type RecipientFilter struct {
	Reference, SubjectRef, State string
	Limit, Offset                int
}

// Recipients lists a shop's recipients, the newest first.
func (f Financial) Recipients(ctx context.Context, p identity.Principal, in RecipientFilter) (out []Recipient, total int, e error) {
	out = []Recipient{}
	if !p.Allows("read") {
		return out, 0, ErrForbidden
	}
	const where = " and ($2='' or reference=$2) and ($3='' or state=$3) and ($4='' or subject_ref=$4)"
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.recipients where tenant_id=$1 and mode='sandbox'"+where, p.TenantID, in.Reference, in.State, in.SubjectRef).Scan(&total); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, recipientColumns+where+" order by created_at desc,id desc limit $5 offset $6", p.TenantID, in.Reference, in.State, in.SubjectRef, in.Limit, in.Offset)
		if e != nil {
			return e
		}
		out, e = pgx.AppendRows(out, rows, pgx.RowToStructByPos[Recipient])
		return e
	})
	return
}

// GetRecipient gives one recipient of the shop.
func (f Financial) GetRecipient(ctx context.Context, p identity.Principal, id string) (out Recipient, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { var x error; out, x = oneRecipient(ctx, tx, p.TenantID, id); return x })
	return
}

// DisableRecipient stops paying out to a recipient. Disabling one that is disabled already changes nothing.
func (f Financial) DisableRecipient(ctx context.Context, p identity.Principal, id string) (out Recipient, e error) {
	if !p.Allows("create") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		tag, e := tx.Exec(ctx, "update cufs.recipients set state='disabled',disabled_by=$3,disabled_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 and state='active'", p.TenantID, id, Actor(p))
		if e != nil {
			return e
		}
		if out, e = oneRecipient(ctx, tx, p.TenantID, id); e != nil || tag.RowsAffected() == 0 {
			return e
		}
		return f.event(ctx, tx, p, "recipient.disabled", id)
	})
	return
}
