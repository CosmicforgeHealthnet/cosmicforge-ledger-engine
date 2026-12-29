package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/jackc/pgx/v5"
)

var (
	ErrStoppedByRisk  = errors.New("stopped by a risk check")
	ErrBankAccountNew = errors.New("the settlement account was changed a short time ago")
	ErrNoCase         = errors.New("no request of this merchant waits for a decision")
)

// paymentAllowed is the risk check of a new payment.
func paymentAllowed(ctx context.Context, tx pgx.Tx, tenant string, amount int64) error {
	var stopped bool
	if e := tx.QueryRow(ctx, "select cufs.payment_stopped($1,$2)", tenant, amount).Scan(&stopped); e != nil {
		return e
	}
	if stopped {
		return ErrStoppedByRisk
	}
	return nil
}

// settlementAllowed makes the money wait for a while after a shop changed where it goes.
func settlementAllowed(ctx context.Context, tx pgx.Tx, tenant string) error {
	var until *time.Time
	if e := tx.QueryRow(ctx, "select cufs.settlement_waits($1)", tenant).Scan(&until); e != nil {
		return e
	}
	if until != nil {
		return ErrBankAccountNew
	}
	return nil
}

// insertRule runs an insert whose first value is the merchant, or null for "all".
func (m Merchants) insertRule(ctx context.Context, merchant, action, sql string, args ...any) error {
	if merchant == "all" {
		if _, e := m.Pool.Exec(ctx, sql, append([]any{nil}, args...)...); e != nil {
			return failed(action, e)
		}
		return nil
	}
	return m.change(ctx, merchant, func(tx pgx.Tx) error {
		if e := audit(ctx, tx, merchant, action); e != nil { // also scopes to the merchant
			return e
		}
		_, e := tx.Exec(ctx, sql, append([]any{merchant}, args...)...)
		return e
	})
}

func shortText(v string, most int) bool {
	return v != "" && strings.TrimSpace(v) == v && len([]rune(v)) <= most
}

// SetRiskRule replaces the risk rule of one kind for a shop, or for every shop without its own when merchant is "all".
func (m Merchants) SetRiskRule(ctx context.Context, merchant string, r financial.RiskRule, reason string) error {
	if e := r.Validate(); e != nil {
		return e
	}
	if !shortText(reason, 200) {
		return errors.New("a rule needs a reason of up to 200 characters")
	}
	return m.insertRule(ctx, merchant, "risk.rule", "insert into cufs.risk_rules(tenant_id,kind,stop_over_minor,review_over_minor,review_count,wait_hours,reason) values($1,$2,$3,$4,$5,$6,$7)",
		r.Kind, r.StopOver, r.ReviewOver, r.ReviewCount, r.WaitHours, reason)
}

// RiskCase is an approved request that a person of CosmicForge has to look at before it is sent.
type RiskCase struct {
	MerchantID  string    `json:"merchant_id"`
	Shop        string    `json:"shop"`
	RequestID   string    `json:"request_id"`
	Kind        string    `json:"kind"`
	Reference   string    `json:"reference"`
	AmountMinor int64     `json:"amount_minor"`
	Reason      string    `json:"reason"`
	Recipient   string    `json:"recipient"`
	Why         string    `json:"why"`
	Since       time.Time `json:"since"`
}

// openCase is a case whose request can still be sent.
const openCase = "c.mode='sandbox' and c.state='in_review' and i.state='approved'"

// RiskCases lists what waits for a decision in every shop, the oldest of each shop first.
func (m Merchants) RiskCases(ctx context.Context) ([]RiskCase, error) {
	out := []RiskCase{}
	e := pgx.BeginFunc(ctx, m.Pool, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx, "select id::text from cufs.tenants order by created_at,id")
		if e != nil {
			return e
		}
		shops, e := pgx.CollectRows(rows, pgx.RowTo[string])
		if e != nil {
			return e
		}
		for _, shop := range shops { // the rows of each shop are only visible in its own scope
			if e = Scope(ctx, tx, shop); e != nil {
				return e
			}
			rows, e := tx.Query(ctx, `select t.id::text,t.name,i.id::text,i.kind,i.reference,i.amount_minor,coalesce(i.reason,''),coalesce(r.holder||', '||r.bank||' '||r.last4,''),c.why,c.created_at
     from cufs.risk_checks c join cufs.intents i on (i.tenant_id,i.mode,i.id)=(c.tenant_id,c.mode,c.intent_id) join cufs.tenants t on t.id=c.tenant_id
     left join cufs.recipients r on (r.tenant_id,r.mode,r.id)=(i.tenant_id,i.mode,i.recipient_id) where c.tenant_id=$1 and `+openCase+" order by c.created_at,i.id", shop)
			if e != nil {
				return e
			}
			if out, e = pgx.AppendRows(out, rows, pgx.RowToStructByPos[RiskCase]); e != nil {
				return e
			}
		}
		return nil
	})
	if e != nil {
		return nil, failed("list cases", e)
	}
	return out, nil
}

// DecideRisk lets a held request go, or stops it. The worker acts on it within a few minutes.
func (m Merchants) DecideRisk(ctx context.Context, merchant, request, decision, by, reason string) error {
	state := map[string]string{"allow": "allowed", "stop": "stopped"}[decision]
	if state == "" {
		return errors.New("decide allow or stop")
	}
	if !financial.ValidID(request) {
		return errors.New("invalid request ID")
	}
	if !shortText(by, 100) || !shortText(reason, 500) {
		return errors.New("say who decides, in up to 100 characters, and why, in up to 500")
	}
	return m.change(ctx, merchant, func(tx pgx.Tx) error {
		if e := Scope(ctx, tx, merchant); e != nil {
			return e
		}
		done, e := tx.Exec(ctx, `update cufs.risk_checks c set state=$3,decided_by=$4,decision_reason=$5,decided_at=now() from cufs.intents i
   where c.tenant_id=$1 and c.intent_id=$2 and (i.tenant_id,i.mode,i.id)=(c.tenant_id,c.mode,c.intent_id) and `+openCase, merchant, request, state, by, reason)
		if e != nil {
			return e
		}
		if done.RowsAffected() == 0 {
			return ErrNoCase
		}
		_, e = tx.Exec(ctx, "insert into cufs.audit_events(tenant_id,mode,actor,action,aggregate_id) values($1,'sandbox','operator-command',$2,$3)", merchant, "risk."+state, request)
		return e
	})
}
