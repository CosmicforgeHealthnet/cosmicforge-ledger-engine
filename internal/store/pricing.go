package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// Pricing is the price list in use. Rates are in hundredths of a percent: 150 is 1.50%.
type Pricing struct {
	Version       string    `json:"version"`
	Live          bool      `json:"live"` // always false: there are only test prices
	EffectiveFrom time.Time `json:"effective_from"`
	Rates         []Rate    `json:"rates"`
}
type Rate struct {
	Channel     string `json:"channel"`
	BasisPoints int64  `json:"basis_points"`
}

// rate gives the rate of a channel. A payment that does not say how it was paid costs the same as a card.
func (p Pricing) rate(channel string) int64 {
	if channel == "" {
		channel = "card"
	}
	for _, r := range p.Rates {
		if r.Channel == channel {
			return r.BasisPoints
		}
	}
	return 0
}
func pricing(ctx context.Context, tx pgx.Tx) (out Pricing, e error) {
	rows, e := tx.Query(ctx, `select version,effective_from,channel,rate_bps from cufs.tariffs
  where version=(select version from cufs.tariffs where effective_from<=now() order by effective_from desc,version desc limit 1) order by channel desc`)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var r Rate
		if e = rows.Scan(&out.Version, &out.EffectiveFrom, &r.Channel, &r.BasisPoints); e != nil {
			return out, e
		}
		out.Rates = append(out.Rates, r)
	}
	if e = rows.Err(); e == nil && len(out.Rates) == 0 {
		e = errors.New("no price list")
	}
	return out, e
}
func (f Financial) Pricing(ctx context.Context, p identity.Principal) (out Pricing, e error) {
	if !p.Allows("read") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error { var x error; out, x = pricing(ctx, tx); return x })
	return
}
