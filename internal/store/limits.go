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
	ErrOverPaymentLimit = errors.New("over the limit for one payment")
	ErrOverDailyLimit   = errors.New("over the limit for a day")
	ErrOverMonthlyLimit = errors.New("over the limit for a month")
)

func limitError(which *string) error {
	if which == nil {
		return nil
	}
	return map[string]error{"payment": ErrOverPaymentLimit, "day": ErrOverDailyLimit, "month": ErrOverMonthlyLimit}[*which]
}

// withinLimits checks a new refund or transfer. The caller holds the payoutLock, so that two requests cannot both take what is left.
func withinLimits(ctx context.Context, tx pgx.Tx, tenant, actor, role, kind string, amount int64) error {
	var which *string
	if e := tx.QueryRow(ctx, "select cufs.over_limit($1,'sandbox',$2,$3,$4,$5,now(),null)", tenant, actor, role, kind, amount).Scan(&which); e != nil {
		return e
	}
	return limitError(which)
}

// stillWithinLimits checks a request that waits for approval: the limits may have changed since it was asked for.
func stillWithinLimits(ctx context.Context, tx pgx.Tx, tenant, id string) error {
	var which *string
	if e := tx.QueryRow(ctx, "select cufs.request_over_limit($1,$2)", tenant, id).Scan(&which); e != nil {
		return e
	}
	return limitError(which)
}

// LimitInUse is a limit that counts now.
type LimitInUse struct {
	financial.Limit
	Since time.Time `json:"since"`
}

// Left says how much of one kind was asked for so far, by the whole shop. Rejected and failed requests do not count.
type Left struct {
	Kind  string `json:"kind"`
	Today string `json:"today_minor"`
	Month string `json:"month_minor"`
}

// Limits are all that count for a shop. Maximum is what CosmicForge allows; the lowest one always wins.
type Limits struct {
	Maximum []financial.Maximum `json:"maximum"`
	Items   []LimitInUse        `json:"items"`
	Used    []Left              `json:"used"`
}

func (f Financial) Limits(ctx context.Context, p identity.Principal) (out Limits, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, `select * from (select distinct on (applies_to,kind) applies_to,kind,per_payment_minor,per_day_minor,per_month_minor,decided_at from cufs.limit_requests
    where tenant_id=$1 and mode='sandbox' and state='approved' order by applies_to,kind,decided_at desc,id desc) l where num_nonnulls(per_payment_minor,per_day_minor,per_month_minor)>0 order by applies_to='shop' desc,applies_to,kind`, p.TenantID)
		if e != nil {
			return e
		}
		out.Items, e = pgx.AppendRows([]LimitInUse{}, rows, func(row pgx.CollectableRow) (l LimitInUse, e error) {
			e = row.Scan(&l.AppliesTo, &l.Kind, &l.PerPayment, &l.PerDay, &l.PerMonth, &l.Since)
			return
		})
		if e != nil {
			return e
		}
		rows, e = tx.Query(ctx, `select kind,per_payment_minor,per_day_minor,per_month_minor from (select distinct on (kind) * from cufs.limit_maximums
    where tenant_id=$1 or tenant_id is null order by kind,tenant_id nulls last,id desc) m where num_nonnulls(per_payment_minor,per_day_minor,per_month_minor)>0 order by kind`, p.TenantID)
		if e != nil {
			return e
		}
		if out.Maximum, e = pgx.AppendRows([]financial.Maximum{}, rows, pgx.RowToStructByPos[financial.Maximum]); e != nil {
			return e
		}
		rows, e = tx.Query(ctx, `select k.kind,coalesce(sum(i.amount_minor) filter (where i.created_at>=date_trunc('day',now() at time zone 'Africa/Lagos') at time zone 'Africa/Lagos'),0)::text,coalesce(sum(i.amount_minor),0)::text
    from unnest(array['refund','transfer']) k(kind) left join cufs.intents i on i.tenant_id=$1 and i.mode='sandbox' and i.kind=k.kind and i.state not in ('rejected','failed')
    and i.created_at>=date_trunc('month',now() at time zone 'Africa/Lagos') at time zone 'Africa/Lagos' group by 1 order by 1`, p.TenantID)
		if e != nil {
			return e
		}
		out.Used, e = pgx.CollectRows(rows, pgx.RowToStructByPos[Left])
		return e
	})
	return
}

// LimitRequest asks to replace the limits of one kind, and says what became of it.
type LimitRequest struct {
	ID string `json:"id"`
	financial.Limit
	Reason         string     `json:"reason"`
	State          string     `json:"state"`
	CreatedBy      string     `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	DecisionReason *string    `json:"decision_reason"`
	DecidedAt      *time.Time `json:"decided_at"`
}

func readLimitRequests(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]LimitRequest, error) {
	rows, e := tx.Query(ctx, `select q.id::text,q.applies_to,q.kind,q.per_payment_minor,q.per_day_minor,q.per_month_minor,q.reason,q.state,q.maker,q.created_at,q.decision_reason,q.decided_at
   from cufs.limit_requests q where q.tenant_id=$1 and q.mode='sandbox'`+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]LimitRequest{}, rows, func(row pgx.CollectableRow) (q LimitRequest, e error) {
		e = row.Scan(&q.ID, &q.AppliesTo, &q.Kind, &q.PerPayment, &q.PerDay, &q.PerMonth, &q.Reason, &q.State, &q.CreatedBy, &q.CreatedAt, &q.DecisionReason, &q.DecidedAt)
		return
	})
}

// LimitRequests lists them, the newest first. An empty state matches all.
func (f Financial) LimitRequests(ctx context.Context, p identity.Principal, state string, limit, offset int) (out []LimitRequest, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.limit_requests where tenant_id=$1 and mode='sandbox' and ($2='' or state=$2)", p.TenantID, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readLimitRequests(ctx, tx, " and ($2='' or q.state=$2) order by q.created_at desc,q.id desc limit $3 offset $4", p.TenantID, state, limit, offset)
		return e
	})
	return
}

// RequestLimit asks for new limits. Only one request for the same limits can wait at a time.
func (f Financial) RequestLimit(ctx context.Context, p identity.Principal, in financial.NewLimit, key string) (out LimitRequest, replay bool, e error) {
	// A shop's server never changes its own limits.
	if p.Role == identity.KeyRole || !p.Allows("create") {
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
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.limit_requests where tenant_id=$1 and mode='sandbox' and maker=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return one(&out)(readLimitRequests(ctx, tx, " and q.id=$2", p.TenantID, id))
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		e = tx.QueryRow(ctx, `insert into cufs.limit_requests(tenant_id,mode,applies_to,kind,per_payment_minor,per_day_minor,per_month_minor,reason,maker,request_key,request_hash)
    values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,$9,$10) returning id::text`, p.TenantID, in.AppliesTo, in.Kind, in.PerPayment, in.PerDay, in.PerMonth, in.Reason, Actor(p), key, hash).Scan(&id)
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if e = one(&out)(readLimitRequests(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "limit.requested", id)
	})
	return
}

// DecideLimit approves or rejects new limits. Approved ones count at once, also for requests that were not sent yet.
func (f Financial) DecideLimit(ctx context.Context, p identity.Principal, id, decision, reason string) (out LimitRequest, e error) {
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
		if e := one(&out)(readLimitRequests(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		owner := p.Role == "owner"
		if out.CreatedBy == Actor(p) && !owner {
			return ErrForbidden
		}
		if out.State != financial.ApprovalPending {
			var same bool
			if e := tx.QueryRow(ctx, "select state=$3 and checker=$4 and decision_reason=$5 from cufs.limit_requests where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		if _, e := tx.Exec(ctx, "update cufs.limit_requests set state=$3,checker=$4,by_owner=$5,decision_reason=$6,decided_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), owner, reason); e != nil {
			return e
		}
		if e := one(&out)(readLimitRequests(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "limit."+decision, id)
	})
	return
}
