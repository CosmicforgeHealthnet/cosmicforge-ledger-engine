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

// ErrTooFewApprovers means that a rule asks for more people than the shop has owners and checkers.
var ErrTooFewApprovers = errors.New("the shop has too few people who can approve")

// approves counts an approval of a request, plan, batch or rule. last says that it completes it, and the caller then writes the
// decision; needed is how many people the decision stands on. Otherwise the approval is kept, and the next person's is awaited.
// The caller has checked who approves, and holds the lock on what is approved.
func (f Financial) approves(ctx context.Context, tx pgx.Tx, p identity.Principal, what, id, reason string) (last bool, needed int, e error) {
	var others int
	var mine *string
	e = tx.QueryRow(ctx, `select cufs.approvers_for($1,$2,$3),cufs.votes_for($1,row($2,$3)::cufs.approval_subject,$4),
   (select reason from cufs.approval_votes where tenant_id=$1 and mode='sandbox' and what=$2 and subject_id=$3 and checker=$4)`, p.TenantID, what, id, Actor(p)).Scan(&needed, &others, &mine)
	if e != nil || others+1 >= needed {
		return e == nil, needed, e
	}
	if mine != nil {
		if *mine != reason {
			e = ErrConflict
		}
		return false, needed, e
	}
	if _, e = tx.Exec(ctx, "insert into cufs.approval_votes(tenant_id,mode,what,subject_id,checker,by_owner,reason) values($1,'sandbox',$2,$3,$4,$5,$6)", p.TenantID, what, id, Actor(p), p.Role == "owner", reason); e != nil {
		return false, needed, e
	}
	_, e = tx.Exec(ctx, "insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) values($1,'sandbox',$2,$3,$4)", p.TenantID, Actor(p), what+".partly_approved", id)
	return false, needed, e
}

// ApprovalRule says from which amounts more than one person must approve. The last approved one of a kind counts.
type ApprovalRule struct {
	ID             string               `json:"id"`
	Kind           string               `json:"kind"`
	Levels         json.RawMessage      `json:"levels"`
	Reason         string               `json:"reason"`
	State          string               `json:"state"`
	InUse          bool                 `json:"in_use"`
	CreatedBy      string               `json:"created_by"`
	CreatedAt      time.Time            `json:"created_at"`
	DecisionReason *string              `json:"decision_reason"`
	DecidedAt      *time.Time           `json:"decided_at"`
	Approvals      *financial.Approvals `json:"approvals,omitempty"`
}

func readApprovalRules(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]ApprovalRule, error) {
	rows, e := tx.Query(ctx, `select q.id::text,q.kind,q.levels,q.reason,q.state,q.state='approved' and not exists(select 1 from cufs.approval_rules n where (n.tenant_id,n.mode,n.kind)=(q.tenant_id,q.mode,q.kind) and n.state='approved' and (n.decided_at,n.id)>(q.decided_at,q.id)),
   q.maker,q.created_at,q.decision_reason,q.decided_at,case q.state when 'approval_pending' then cufs.approvals_of(q.tenant_id,'rule',q.id) end from cufs.approval_rules q where q.tenant_id=$1 and q.mode='sandbox'`+where, args...)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]ApprovalRule{}, rows, pgx.RowToStructByPos[ApprovalRule])
}

// ApprovalRules lists them, the newest first. An empty state matches all.
func (f Financial) ApprovalRules(ctx context.Context, p identity.Principal, state string, limit, offset int) (out []ApprovalRule, total int, e error) {
	if !p.Allows("read") {
		return nil, 0, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select count(*) from cufs.approval_rules where tenant_id=$1 and mode='sandbox' and ($2='' or state=$2)", p.TenantID, state).Scan(&total); e != nil {
			return e
		}
		var e error
		out, e = readApprovalRules(ctx, tx, " and ($2='' or q.state=$2) order by q.created_at desc,q.id desc limit $3 offset $4", p.TenantID, state, limit, offset)
		return e
	})
	return
}

// enoughPeople refuses a rule that nobody could follow.
func enoughPeople(ctx context.Context, tx pgx.Tx, tenant string, most int) error {
	var there int
	e := tx.QueryRow(ctx, "select cufs.possible_approvers($1)", tenant).Scan(&there)
	if e == nil && most > there && most > 1 {
		e = ErrTooFewApprovers
	}
	return e
}

// RequestApprovalRule asks for a new rule. Only one for each kind can wait at a time.
func (f Financial) RequestApprovalRule(ctx context.Context, p identity.Principal, in financial.NewApprovalRule, key string) (out ApprovalRule, replay bool, e error) {
	// A shop's server never changes who must approve.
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
		e := tx.QueryRow(ctx, "select id::text,request_hash from cufs.approval_rules where tenant_id=$1 and mode='sandbox' and maker=$2 and request_key=$3", p.TenantID, Actor(p), key).Scan(&id, &old)
		if e == nil {
			if old != hash {
				return ErrConflict
			}
			replay = true
			return one(&out)(readApprovalRules(ctx, tx, " and q.id=$2", p.TenantID, id))
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if e = enoughPeople(ctx, tx, p.TenantID, in.Most()); e != nil {
			return e
		}
		levels, _ := json.Marshal(in.Levels)
		e = tx.QueryRow(ctx, "insert into cufs.approval_rules(tenant_id,mode,kind,levels,reason,maker,request_key,request_hash) values($1,'sandbox',$2,$3,$4,$5,$6,$7) returning id::text", p.TenantID, in.Kind, levels, in.Reason, Actor(p), key, hash).Scan(&id)
		if isUnique(e) {
			return ErrConflict
		}
		if e != nil {
			return e
		}
		if e = one(&out)(readApprovalRules(ctx, tx, " and q.id=$2", p.TenantID, id)); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "approval_rule.requested", id)
	})
	return
}

// DecideApprovalRule approves or rejects a rule. It counts for every approval from then on, also of what waits already.
// It needs as many people as the rule that it replaces asks for at most.
func (f Financial) DecideApprovalRule(ctx context.Context, p identity.Principal, id, decision, reason string) (out ApprovalRule, e error) {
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
		read := func() error { return one(&out)(readApprovalRules(ctx, tx, " and q.id=$2", p.TenantID, id)) }
		if e := read(); e != nil {
			return e
		}
		owner := p.Role == "owner"
		if out.CreatedBy == Actor(p) && !owner {
			return ErrForbidden
		}
		if out.State != financial.ApprovalPending {
			var same bool
			if e := tx.QueryRow(ctx, "select state=$3 and checker=$4 and decision_reason=$5 from cufs.approval_rules where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), reason).Scan(&same); e != nil {
				return e
			}
			if !same {
				return ErrConflict
			}
			return nil
		}
		if decision == financial.Approved {
			in := financial.NewApprovalRule{}
			if e := json.Unmarshal(out.Levels, &in.Levels); e != nil {
				return e
			}
			if e := enoughPeople(ctx, tx, p.TenantID, in.Most()); e != nil {
				return e
			}
			last, _, e := f.approves(ctx, tx, p, "rule", id, reason)
			if e != nil {
				return e
			}
			if !last {
				return read()
			}
		}
		if _, e := tx.Exec(ctx, "update cufs.approval_rules set state=$3,checker=$4,by_owner=$5,decision_reason=$6,decided_at=now() where tenant_id=$1 and mode='sandbox' and id=$2", p.TenantID, id, decision, Actor(p), owner, reason); e != nil {
			return e
		}
		if e := read(); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "approval_rule."+decision, id)
	})
	return
}
