package store

import (
	"context"
	"crypto/rand"
	"errors"
	"net/netip"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Key prefixes say what a key is, so a leaked key is recognised by secret scanners and by people.
const (
	SecretPrefix      = "sk_test_"
	PublishablePrefix = "pk_test_"
	// MaxSecretKeys is how many secret keys one application may have at once.
	MaxSecretKeys = 5
)

var (
	// ErrTooManyKeys means the application already has MaxSecretKeys active secret keys.
	ErrTooManyKeys = errors.New("too many active secret keys")
	// ErrInvalid means the request asks for something that cannot exist, such as a key without a name.
	ErrInvalid = errors.New("invalid")
)

// APIKey is a key as people see it: never the secret itself, only its last four characters.
type APIKey struct {
	ID            string     `json:"id"`
	ApplicationID string     `json:"application_id"`
	Kind          string     `json:"kind"`
	Label         string     `json:"label"`
	Hint          string     `json:"hint"`
	Value         *string    `json:"value"` // a publishable key only
	AllowedIPs    []string   `json:"allowed_ips"`
	CreatedBy     string     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	LastUsedAt    *time.Time `json:"last_used_at"`
	RevokedAt     *time.Time `json:"revoked_at"`
	Replaces      *string    `json:"replaces"`
}

// NewKey is what a person asks for. AllowedIPs are addresses or ranges such as 203.0.113.7 or 203.0.113.0/24.
type NewKey struct {
	Kind       string   `json:"kind"`
	Label      string   `json:"label"`
	AllowedIPs []string `json:"allowed_ips"`
}

// Ranges turns the allowed addresses into ranges; a single address becomes a range of one.
func (k NewKey) Ranges() ([]netip.Prefix, bool) {
	if len(k.AllowedIPs) > 10 {
		return nil, false
	}
	out := make([]netip.Prefix, 0, len(k.AllowedIPs))
	for _, v := range k.AllowedIPs {
		v = strings.TrimSpace(v)
		if p, e := netip.ParsePrefix(v); e == nil && p == p.Masked() {
			out = append(out, p)
			continue
		}
		a, e := netip.ParseAddr(v)
		if e != nil || a.Zone() != "" {
			return nil, false
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, true
}

// Valid checks the kind and the label: a short name without control characters.
func (k NewKey) Valid() bool {
	label := strings.TrimSpace(k.Label)
	if (k.Kind != "secret" && k.Kind != "publishable") || label == "" || len([]rune(label)) > 60 || strings.ContainsFunc(label, func(r rune) bool { return r < 32 || r == 127 }) {
		return false
	}
	_, ok := k.Ranges()
	return ok
}

func newToken(kind string) string {
	if kind == "secret" {
		return SecretPrefix + rand.Text() + rand.Text()
	}
	return PublishablePrefix + rand.Text()
}

const keyColumns = `id::text,application_id::text,kind,label,last4,public_value,allowed_ips,created_by,created_at,last_used_at,revoked_at,replaces::text`

func scanKey(row pgx.Row) (k APIKey, e error) {
	var last4 string
	var ranges []netip.Prefix
	e = row.Scan(&k.ID, &k.ApplicationID, &k.Kind, &k.Label, &last4, &k.Value, &ranges, &k.CreatedBy, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.Replaces)
	prefix := SecretPrefix
	if k.Kind == "publishable" {
		prefix = PublishablePrefix
	}
	k.Hint = prefix + "…" + last4
	k.AllowedIPs = make([]string, len(ranges))
	for i, p := range ranges {
		k.AllowedIPs[i] = p.String()
		if p.IsSingleIP() {
			k.AllowedIPs[i] = p.Addr().String()
		}
	}
	return
}

// Keys lists an application's keys, active ones first, newest first.
func (f Financial) Keys(ctx context.Context, p identity.Principal, app string) (out []APIKey, e error) {
	out = []APIKey{}
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := application(ctx, tx, p.TenantID, app); e != nil {
			return e
		}
		rows, e := tx.Query(ctx, `select `+keyColumns+` from cufs.api_keys where tenant_id=$1 and mode='sandbox' and application_id=$2
   order by revoked_at is not null, created_at desc, id`, p.TenantID, app)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			k, e := scanKey(rows)
			if e != nil {
				return e
			}
			out = append(out, k)
		}
		return rows.Err()
	})
	return
}
func application(ctx context.Context, tx pgx.Tx, tenant, app string) error {
	var found bool
	if e := tx.QueryRow(ctx, `select exists(select 1 from cufs.applications where tenant_id=$1 and mode='sandbox' and id=$2)`, tenant, app).Scan(&found); e != nil {
		return e
	}
	if !found {
		return ErrNotFound
	}
	return nil
}
func insertKey(ctx context.Context, tx pgx.Tx, p identity.Principal, app string, in NewKey, ranges []netip.Prefix, replaces *string) (APIKey, string, error) {
	token := newToken(in.Kind)
	var public *string
	if in.Kind == "publishable" {
		public = &token
	}
	k, e := scanKey(tx.QueryRow(ctx, `insert into cufs.api_keys(tenant_id,mode,application_id,kind,label,token_hash,public_value,last4,allowed_ips,created_by,replaces)
  values($1,'sandbox',$2,$3,$4,$5,$6,$7,$8,$9,$10::uuid) returning `+keyColumns,
		p.TenantID, app, in.Kind, strings.TrimSpace(in.Label), Digest(token), public, token[len(token)-4:], ranges, Actor(p), replaces))
	var pg *pgconn.PgError
	switch {
	case errors.As(e, &pg) && pg.Code == "23514" && strings.Contains(pg.Message, "too many"):
		return k, "", ErrTooManyKeys
	case isUnique(e): // an application has one publishable key at a time
		return k, "", ErrConflict
	case isMissing(e):
		return k, "", ErrNotFound
	}
	return k, token, e
}

// CreateKey makes a key and gives its value this once. Nothing can show a secret key again.
func (f Financial) CreateKey(ctx context.Context, p identity.Principal, app string, in NewKey) (out APIKey, token string, e error) {
	if !p.Allows("manage") {
		return out, "", ErrForbidden
	}
	ranges, ok := in.Ranges()
	if !in.Valid() || !ok {
		return out, "", ErrInvalid
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if e := application(ctx, tx, p.TenantID, app); e != nil {
			return e
		}
		var x error
		if out, token, x = insertKey(ctx, tx, p, app, in, ranges, nil); x != nil {
			return x
		}
		return f.event(ctx, tx, p, "api_key.created", out.ID)
	})
	return
}

// activeKey locks a key of the application that is still active.
func activeKey(ctx context.Context, tx pgx.Tx, tenant, app, id string) (APIKey, error) {
	k, e := scanKey(tx.QueryRow(ctx, `select `+keyColumns+` from cufs.api_keys where tenant_id=$1 and mode='sandbox' and application_id=$2 and id=$3 for update`, tenant, app, id))
	if errors.Is(e, pgx.ErrNoRows) {
		return k, ErrNotFound
	}
	if e == nil && k.RevokedAt != nil {
		return k, ErrConflict
	}
	return k, e
}
func revoke(ctx context.Context, tx pgx.Tx, p identity.Principal, id string) error {
	_, e := tx.Exec(ctx, `update cufs.api_keys set revoked_by=$3,revoked_at=now() where tenant_id=$1 and mode='sandbox' and id=$2 and revoked_at is null`, p.TenantID, id, Actor(p))
	return e
}

// KeyKind tells which kind of key an id is, so the caller can ask for a second step first.
func (f Financial) KeyKind(ctx context.Context, p identity.Principal, app, id string) (kind string, e error) {
	if !p.Allows("manage") {
		return "", ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx, `select kind from cufs.api_keys where tenant_id=$1 and mode='sandbox' and application_id=$2 and id=$3`, p.TenantID, app, id).Scan(&kind)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return e
	})
	return
}

// RevokeKey stops a key at once. Revoking is final.
func (f Financial) RevokeKey(ctx context.Context, p identity.Principal, app, id string) (out APIKey, e error) {
	if !p.Allows("manage") {
		return out, ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		if _, e := activeKey(ctx, tx, p.TenantID, app, id); e != nil {
			return e
		}
		if e := revoke(ctx, tx, p, id); e != nil {
			return e
		}
		var x error
		if out, x = scanKey(tx.QueryRow(ctx, `select `+keyColumns+` from cufs.api_keys where tenant_id=$1 and mode='sandbox' and id=$2`, p.TenantID, id)); x != nil {
			return x
		}
		return f.event(ctx, tx, p, "api_key.revoked", id)
	})
	return
}

// RotateKey replaces a key with a new one of the same kind, name and addresses. The old one stops at once.
func (f Financial) RotateKey(ctx context.Context, p identity.Principal, app, id string) (out APIKey, token string, e error) {
	if !p.Allows("manage") {
		return out, "", ErrForbidden
	}
	e = Scoped(ctx, f.Pool, p.TenantID, func(tx pgx.Tx) error {
		old, e := activeKey(ctx, tx, p.TenantID, app, id)
		if e != nil {
			return e
		}
		in := NewKey{Kind: old.Kind, Label: old.Label, AllowedIPs: old.AllowedIPs}
		ranges, _ := in.Ranges()
		if e := revoke(ctx, tx, p, id); e != nil {
			return e
		}
		if out, token, e = insertKey(ctx, tx, p, app, in, ranges, &id); e != nil {
			return e
		}
		if e := f.event(ctx, tx, p, "api_key.revoked", id); e != nil {
			return e
		}
		return f.event(ctx, tx, p, "api_key.created", out.ID)
	})
	return
}

// KeyHolder is what a secret key may do: it belongs to one shop and, if it says so, to some addresses.
type KeyHolder struct {
	ID            string
	AllowedIPs    []netip.Prefix
	ApplicationID string
}

// SecretKey finds the active secret key with this value in this shop.
func (d Directory) SecretKey(ctx context.Context, token, tenant string) (KeyHolder, error) {
	var k KeyHolder
	if !strings.HasPrefix(token, SecretPrefix) || len(token) != len(SecretPrefix)+52 {
		return k, identity.ErrUnauthenticated
	}
	e := d.Pool.QueryRow(ctx, "select id::text,allowed_ips,application_id::text from cufs.api_key_principal($1,$2::uuid)", Digest(token), tenant).Scan(&k.ID, &k.AllowedIPs, &k.ApplicationID)
	if errors.Is(e, pgx.ErrNoRows) {
		return k, identity.ErrUnauthenticated
	}
	if e != nil {
		return k, errors.Join(identity.ErrUnavailable, e)
	}
	return k, nil
}
