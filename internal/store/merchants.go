package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Roles a member can hold. A person has exactly one per merchant, so nobody can both request and approve.
var Roles = []string{"owner", "maker", "checker", "developer", "auditor", "sandbox_operator"}

var (
	ErrMerchantNotFound = errors.New("no active merchant with that ID")
	ErrMemberNotFound   = errors.New("that user is not an active member of this merchant")
	ErrLastOwner        = errors.New("refused: this is the merchant's only owner; add another owner first")
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Merchants administers merchants and their members. It needs the migration role:
// the API's own database account deliberately cannot change who has access.
type Merchants struct{ Pool *pgxpool.Pool }

type Member struct {
	User string `json:"user"`
	Role string `json:"role"`
}
type Merchant struct {
	ID        string    `json:"merchant_id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	Members   []Member  `json:"members"`
}

// member finds the account behind an email.
func (m Merchants) member(ctx context.Context, user string) (identity.Principal, error) {
	email, ok := Email(user)
	if !ok {
		return identity.Principal{}, errors.New("give the email of the member's account")
	}
	p := identity.Principal{Issuer: AccountIssuer}
	e := m.Pool.QueryRow(ctx, "select id::text from cufs.accounts where email=$1 and active", email).Scan(&p.Subject)
	if errors.Is(e, pgx.ErrNoRows) {
		return p, ErrAccountNotFound
	}
	if e != nil {
		return p, failed("find the account", e)
	}
	return p, nil
}

// Create adds a merchant with its first owner.
func (m Merchants) Create(ctx context.Context, name, owner string) (Merchant, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 120 {
		return Merchant{}, errors.New("the merchant name must be 1 to 120 characters")
	}
	who, e := m.member(ctx, owner)
	if e != nil {
		return Merchant{}, e
	}
	out := Merchant{Name: name, Members: []Member{{owner, "owner"}}}
	e = pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "insert into cufs.tenants(name) values($1) returning id::text,created_at", name).Scan(&out.ID, &out.CreatedAt); e != nil {
			return e
		}
		if e := put(ctx, tx, out.ID, who, "owner"); e != nil {
			return e
		}
		return audit(ctx, tx, out.ID, "merchant.created owner="+who.Subject)
	})
	if e != nil {
		return Merchant{}, failed("create merchant", e)
	}
	return out, nil
}

// SetMember adds a member, or changes the role of an existing or removed one.
func (m Merchants) SetMember(ctx context.Context, merchant, user, role string) error {
	who, e := m.member(ctx, user)
	if e != nil {
		return e
	}
	if !slices.Contains(Roles, role) {
		return errors.New("the role must be one of: " + strings.Join(Roles, ", "))
	}
	return m.change(ctx, merchant, func(tx pgx.Tx) error {
		if role != "owner" {
			if e := keepOwner(ctx, tx, merchant, who); e != nil {
				return e
			}
		}
		if e := put(ctx, tx, merchant, who, role); e != nil {
			return e
		}
		return audit(ctx, tx, merchant, "member.set user="+who.Subject+" role="+role)
	})
}

// RemoveMember ends a member's access. The record is kept, because past actions refer to it.
func (m Merchants) RemoveMember(ctx context.Context, merchant, user string) error {
	who, e := m.member(ctx, user)
	if e != nil {
		return e
	}
	return m.change(ctx, merchant, func(tx pgx.Tx) error {
		if e := keepOwner(ctx, tx, merchant, who); e != nil {
			return e
		}
		r, e := tx.Exec(ctx, "update cufs.memberships set active=false where tenant_id=$1 and issuer=$2 and subject=$3 and active", merchant, who.Issuer, who.Subject)
		if e != nil {
			return e
		}
		if r.RowsAffected() == 0 {
			return ErrMemberNotFound
		}
		return audit(ctx, tx, merchant, "member.removed user="+who.Subject)
	})
}

// List returns active merchants with their active members.
func (m Merchants) List(ctx context.Context) ([]Merchant, error) {
	rows, e := m.Pool.Query(ctx, `select t.id::text,t.name,t.created_at,coalesce(a.email,m.subject),m.role from cufs.tenants t
 left join cufs.memberships m on m.tenant_id=t.id and m.active and m.issuer=$1
 left join cufs.accounts a on a.id::text=m.subject
 where t.active order by t.created_at,t.id,m.role,coalesce(a.email,m.subject)`, AccountIssuer)
	if e != nil {
		return nil, failed("list merchants", e)
	}
	defer rows.Close()
	out := []Merchant{}
	for rows.Next() {
		x := Merchant{Members: []Member{}}
		var user, role *string
		if e = rows.Scan(&x.ID, &x.Name, &x.CreatedAt, &user, &role); e != nil {
			return nil, failed("list merchants", e)
		}
		if len(out) == 0 || out[len(out)-1].ID != x.ID {
			out = append(out, x)
		}
		if user != nil && role != nil {
			last := &out[len(out)-1]
			last.Members = append(last.Members, Member{*user, *role})
		}
	}
	if e = rows.Err(); e != nil {
		return nil, failed("list merchants", e)
	}
	return out, nil
}

// change locks the merchant, so that two simultaneous changes cannot both remove an owner.
func (m Merchants) change(ctx context.Context, merchant string, fn func(pgx.Tx) error) error {
	if !uuid.MatchString(merchant) {
		return errors.New("invalid merchant ID")
	}
	e := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, "select id::text from cufs.tenants where id=$1 and active for update", merchant).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrMerchantNotFound
		}
		if e != nil {
			return e
		}
		return fn(tx)
	})
	if e == nil || errors.Is(e, ErrMerchantNotFound) || errors.Is(e, ErrMemberNotFound) || errors.Is(e, ErrLastOwner) {
		return e
	}
	return failed("change members", e)
}

// SetMaximum says how much may leave a shop at most, or every shop that has no maximum of its own when merchant is "all".
// Shops cannot change it. It counts at once, also for requests that were not sent yet.
func (m Merchants) SetMaximum(ctx context.Context, merchant string, in financial.Maximum, reason string) error {
	limit := financial.NewLimit{Limit: financial.Limit{AppliesTo: "shop", Kind: in.Kind, PerPayment: in.PerPayment, PerDay: in.PerDay, PerMonth: in.PerMonth}, Reason: reason}
	if e := limit.Validate(); e != nil {
		return e
	}
	const insert = "insert into cufs.limit_maximums(tenant_id,kind,per_payment_minor,per_day_minor,per_month_minor,reason) values($1,$2,$3,$4,$5,$6)"
	if merchant == "all" {
		if _, e := m.Pool.Exec(ctx, insert, nil, in.Kind, in.PerPayment, in.PerDay, in.PerMonth, reason); e != nil {
			return failed("set the maximum", e)
		}
		return nil
	}
	return m.change(ctx, merchant, func(tx pgx.Tx) error {
		if e := audit(ctx, tx, merchant, "limit.maximum"); e != nil { // also scopes to the merchant
			return e
		}
		_, e := tx.Exec(ctx, insert, merchant, in.Kind, in.PerPayment, in.PerDay, in.PerMonth, reason)
		return e
	})
}

func keepOwner(ctx context.Context, tx pgx.Tx, merchant string, who identity.Principal) error {
	var owner, others bool
	if e := tx.QueryRow(ctx, `select coalesce(bool_or(subject=$3),false),coalesce(bool_or(subject<>$3),false)
 from cufs.memberships where tenant_id=$1 and issuer=$2 and role='owner' and active`, merchant, who.Issuer, who.Subject).Scan(&owner, &others); e != nil {
		return e
	}
	if owner && !others {
		return ErrLastOwner
	}
	return nil
}

func put(ctx context.Context, tx pgx.Tx, merchant string, who identity.Principal, role string) error {
	_, e := tx.Exec(ctx, `insert into cufs.memberships(tenant_id,issuer,subject,role) values($1,$2,$3,$4)
 on conflict(tenant_id,issuer,subject) do update set role=excluded.role,active=true`, merchant, who.Issuer, who.Subject, role)
	return e
}

func audit(ctx context.Context, tx pgx.Tx, merchant, action string) error {
	if e := Scope(ctx, tx, merchant); e != nil {
		return e
	}
	_, e := tx.Exec(ctx, "insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) values($1,'sandbox','operator-command',$2,$1)", merchant, action)
	return e
}

func failed(what string, e error) error {
	return fmt.Errorf("could not %s (%s)", what, telemetry.Describe(e))
}
