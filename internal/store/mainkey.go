package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// KeyInUse writes down that this process uses the main key, and refuses one that cannot open what exists. It gives
// the key back without the retired ones. docs/KEYS.md explains how a key is changed.
func KeyInUse(ctx context.Context, p *pgxpool.Pool, k secondstep.Key) (secondstep.Key, error) {
	rows, e := p.Query(ctx, "select id,leaked,retired from cufs.main_key_used($1,$2)", k.ID(), k.Others())
	var retired, leaked []string
	if e == nil {
		var id string
		var isLeaked, isRetired bool
		_, e = pgx.ForEachRow(rows, []any{&id, &isLeaked, &isRetired}, func() error {
			if isLeaked {
				leaked = append(leaked, id)
			}
			if isRetired {
				retired = append(retired, id)
			}
			return nil
		})
	}
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF023":
			return k, telemetry.SafeError("SECOND_STEP_KEY is key " + pg.Message + ", which was retired. See docs/KEYS.md")
		case "CF024":
			return k, telemetry.SafeError("SECOND_STEP_KEY is not the key that existing data needs. Key " + pg.Message + " is missing: put it back, or into SECOND_STEP_KEY_OTHERS. See docs/KEYS.md")
		case "CF025":
			return k, telemetry.SafeError("start once with only the main key that is in use, before adding SECOND_STEP_KEY_OTHERS. See docs/KEYS.md")
		}
	}
	if e != nil {
		return k, failed("check the main key", e)
	}
	return k.Without(retired, leaked), nil
}

const moveAtOnce = 200

// MoveToKey seals again, with the main key, what other keys sealed or calculated: authenticator secrets and webhook secrets.
// What cannot be read stays as it is and is counted.
func MoveToKey(ctx context.Context, p *pgxpool.Pool, k secondstep.Key) (moved, stuck int, e error) {
	count := func(ok bool) {
		if ok {
			moved++
		}
	}
	type sealed struct {
		ID, Account string
		Secret      []byte
	}
	for after := "00000000-0000-0000-0000-000000000000"; ; {
		rows, e := p.Query(ctx, "select id::text,account::text,secret from cufs.authenticators_to_move($1,$2,$3)", k.ID(), after, moveAtOnce)
		if e != nil {
			return moved, stuck, e
		}
		list, e := pgx.CollectRows(rows, pgx.RowToStructByPos[sealed])
		if e != nil {
			return moved, stuck, e
		}
		for _, x := range list {
			after = x.ID
			secret, e := k.Open(x.Account, x.Secret)
			if e != nil {
				stuck++
				continue
			}
			again, e := k.Seal(x.Account, secret)
			if e != nil {
				return moved, stuck, e
			}
			var ok bool
			if e = p.QueryRow(ctx, "select cufs.authenticator_moved($1,$2,$3,$4)", x.ID, x.Secret, again, k.ID()).Scan(&ok); e != nil {
				return moved, stuck, e
			}
			count(ok)
		}
		if len(list) < moveAtOnce {
			break
		}
	}
	type endpoint struct {
		Tenant, ID, Key, Nonce string
		Previous               *string
		Sealed, SealedPrevious []byte
	}
	rows, e := p.Query(ctx, "select tenant::text,id::text,key_id,nonce,previous_nonce,sealed,sealed_previous from cufs.endpoints_to_move($1)", k.ID())
	if e != nil {
		return moved, stuck, e
	}
	list, e := pgx.CollectRows(rows, pgx.RowToStructByPos[endpoint])
	if e != nil {
		return moved, stuck, e
	}
	keep := func(x endpoint, nonce string, kept []byte) ([]byte, error) {
		secret, e := k.WebhookSecretOf(x.Key, x.ID, nonce, kept)
		if e != nil {
			return nil, e
		}
		return k.KeepWebhookSecret(x.ID, secret)
	}
	for _, x := range list {
		now, e := keep(x, x.Nonce, x.Sealed)
		var previous []byte
		if e == nil && x.Previous != nil {
			previous, e = keep(x, *x.Previous, x.SealedPrevious)
		}
		if e != nil {
			stuck++
			continue
		}
		var ok bool
		if e = p.QueryRow(ctx, "select cufs.endpoint_moved($1,$2,$3,$4,$5,$6,$7)", x.Tenant, x.ID, x.Nonce, k.ID(), now, previous, newNonce()).Scan(&ok); e != nil {
			return moved, stuck, e
		}
		count(ok)
	}
	return moved, stuck, nil
}

// MainKey is what the operator sees of one main key: its name and what still depends on it, never the key.
type MainKey struct {
	ID              string     `json:"key"`
	InUse           bool       `json:"in_use"`
	StartedAt       time.Time  `json:"first_used_at"`
	SeenAt          time.Time  `json:"last_used_at"`
	LeakedAt        *time.Time `json:"leaked_at,omitempty"`
	LeakReason      *string    `json:"leak_reason,omitempty"`
	RetiredAt       *time.Time `json:"retired_at,omitempty"`
	RetireReason    *string    `json:"retire_reason,omitempty"`
	CodesEnded      *int       `json:"people_whose_backup_codes_ended,omitempty"`
	Authenticators  int        `json:"authenticator_apps"`
	Endpoints       int        `json:"webhook_endpoints"`
	OpenLinks       int        `json:"open_checkout_links"`
	WithBackupCodes int        `json:"people_with_backup_codes"`
}

// MainKeys lists every main key there ever was, the newest first.
func (m Merchants) MainKeys(ctx context.Context) ([]MainKey, error) {
	rows, e := m.Pool.Query(ctx, `select k.id,k.id=cufs.key_in_use(),k.started_at,k.seen_at,k.leaked_at,k.leak_reason,k.retired_at,k.retire_reason,k.codes_ended,l.authenticators,l.endpoints,l.links,l.people
 from cufs.main_keys k cross join lateral cufs.main_key_left(k.id) l order by k.started_at desc,k.id`)
	if e != nil {
		return nil, failed("list the main keys", e)
	}
	out, e := pgx.CollectRows(rows, pgx.RowToStructByPos[MainKey])
	if e != nil {
		return nil, failed("list the main keys", e)
	}
	return out, nil
}

// EndMainKey retires a key that nothing important depends on any more, or marks one as leaked.
func (m Merchants) EndMainKey(ctx context.Context, id, reason string, leaked bool) error {
	if !shortText(reason, 500) {
		return errors.New("give a reason")
	}
	query := "select cufs.main_key_retire($1,$2)"
	if leaked {
		query = "select cufs.main_key_leaked($1,$2)"
	}
	_, e := m.Pool.Exec(ctx, query, id, reason)
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF024":
			return errors.New("no main key with that name; list them with keys")
		case "CF023":
			return errors.New("that was done already")
		case "CF028":
			return fmt.Errorf("not retired: %s", pg.Message)
		}
	}
	if e != nil {
		return failed("change the record of the main key", e)
	}
	return nil
}
