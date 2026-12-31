package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/password"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// AccountIssuer marks members who sign in with our own accounts; their subject is the account ID.
const AccountIssuer = "cosmicforge-pay"

var (
	ErrWrongLogin      = errors.New("wrong email or password")
	ErrCodeInvalid     = errors.New("the code is wrong, used or expired")
	ErrAccountNotFound = errors.New("no active account with that email")
)

var address = regexp.MustCompile(`^[a-z0-9.!#$%&'*+/=?^_{|}~-]{1,64}@[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$`)

// Email returns the single form in which an address is stored, or false when it is not an address.
func Email(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	return s, len(s) <= 254 && address.MatchString(s)
}

// SecretLength is the length of session tokens and password codes: more than 256 random bits.
const SecretLength = 52

// NewSecret makes a session token or code; Digest is the only form in which one is stored.
func NewSecret() string { return rand.Text() + rand.Text() }
func Digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// Account is a signed-in person. Actor is how their records name them.
type Account struct {
	Email string `json:"email"`
	Actor string `json:"actor"`
}

func account(id, email string) Account {
	return Account{Email: email, Actor: Actor(identity.Principal{Issuer: AccountIssuer, Subject: id})}
}

// Accounts signs people in. It implements identity.Verifier for session tokens.
type Accounts struct {
	Pool *pgxpool.Pool
	// Announce queues an account event, so that the worker tells the person about it.
	Announce func(ctx context.Context, tx pgx.Tx, event string) error
	// AnnounceSignUp queues the email that answers a sign-up.
	AnnounceSignUp func(ctx context.Context, tx pgx.Tx, id string) error
	// AnnounceInvitation queues the email that invites a person to a shop.
	AnnounceInvitation func(ctx context.Context, tx pgx.Tx, id string) error
	// AnnounceTeam queues a change of a shop's team, so that the worker tells the people about it.
	AnnounceTeam func(ctx context.Context, tx pgx.Tx, id string) error
	// AnnounceMail queues an email to an address that is not, or no longer, the account's.
	AnnounceMail func(ctx context.Context, tx pgx.Tx, id string) error
	// AnnounceCode queues the email with the code of a challenge.
	AnnounceCode func(ctx context.Context, tx pgx.Tx, id string) error
	// Queues puts events and messages back into the worker's queues.
	Queues Queues
	Steps  secondstep.Key
}

func (a Accounts) directory() Directory { return Directory{Pool: a.Pool} }

// SignIn checks a password. It opens a session on a device that the person trusts; otherwise it returns the
// second step that is still needed, and no token. Every refusal looks the same to the caller.
// The device is a random value the browser keeps; browser describes it for the person.
func (a Accounts) SignIn(ctx context.Context, email, pass, device, browser string) (Account, string, *Step, error) {
	var id, hash string
	e := a.Pool.QueryRow(ctx, "select id::text,password_hash from cufs.account_password($1)", email).Scan(&id, &hash)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return Account{}, "", nil, e
	}
	ok, e := password.Matches(ctx, pass, hash)
	if e != nil {
		return Account{}, "", nil, e
	}
	if ok {
		step, e := a.challenge(ctx, "select method,challenge::text from cufs.begin_sign_in($1,$2,$3,$4)", id, hash, Digest(device))
		switch {
		case errors.Is(e, pgx.ErrNoRows):
			ok = false // the password changed at this very moment
		case e != nil:
			return Account{}, "", nil, e
		case step.Method != trusted:
			return Account{}, "", &step, nil
		}
	}
	token := NewSecret()
	if ok {
		e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
			var alert *string
			if e := tx.QueryRow(ctx, "select opened,alert::text from cufs.open_session($1,$2,$3,$4,$5)", id, hash, Digest(token), Digest(device), browser).Scan(&ok, &alert); e != nil || alert == nil {
				return e
			}
			return a.Announce(ctx, tx, *alert)
		})
		if e != nil {
			return Account{}, "", nil, e
		}
	}
	if !ok {
		if _, e = a.Pool.Exec(ctx, "select cufs.sign_in_failed($1)", email); e != nil {
			return Account{}, "", nil, e
		}
		return Account{}, "", nil, ErrWrongLogin
	}
	return account(id, email), token, nil, nil
}
func (a Accounts) session(ctx context.Context, token string) (id, email string, e error) {
	e = a.Pool.QueryRow(ctx, "select id::text,email from cufs.session_account($1)", Digest(token)).Scan(&id, &email)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", "", identity.ErrUnauthenticated
	}
	if e != nil {
		return "", "", errors.Join(identity.ErrUnavailable, e)
	}
	return id, email, nil
}

// Session tells who a session belongs to, and keeps it open.
func (a Accounts) Session(ctx context.Context, token string) (Account, error) {
	id, email, e := a.session(ctx, token)
	if e != nil {
		return Account{}, e
	}
	return account(id, email), nil
}
func (a Accounts) SignOut(ctx context.Context, token string) error {
	_, e := a.Pool.Exec(ctx, "select cufs.close_session($1)", Digest(token))
	return e
}

// SetPassword uses a code to choose a password. It ends every open session of the account.
func (a Accounts) SetPassword(ctx context.Context, code, pass string) error {
	var email string
	if e := a.Pool.QueryRow(ctx, "select cufs.password_code_email($1)", Digest(code)).Scan(&email); e != nil {
		return e
	}
	if email == "" {
		return ErrCodeInvalid
	}
	if e := password.Check(pass, email); e != nil {
		return e
	}
	hash, e := password.Hash(ctx, pass)
	if e != nil {
		return e
	}
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var event *string
		if e := tx.QueryRow(ctx, "select cufs.set_password($1,$2)::text", Digest(code), hash).Scan(&event); e != nil {
			return e
		}
		if event == nil {
			return ErrCodeInvalid
		}
		return a.Announce(ctx, tx, *event)
	})
}

// RequestPassword asks the worker to email a link for choosing a password, if the account exists.
func (a Accounts) RequestPassword(ctx context.Context, email string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var event string
		if e := tx.QueryRow(ctx, "select cufs.request_password($1)::text", email).Scan(&event); e != nil {
			return e
		}
		return a.Announce(ctx, tx, event)
	})
}
func (a Accounts) Verify(ctx context.Context, token, tenant string) (identity.Principal, error) {
	id, _, e := a.session(ctx, token)
	if e != nil {
		return identity.Principal{}, e
	}
	p, e := a.directory().Membership(ctx, AccountIssuer, id, tenant)
	if e != nil {
		return p, e
	}
	if e = a.Pool.QueryRow(ctx, "select cufs.session_fresh($1)", Digest(token)).Scan(&p.Verified); e != nil {
		return identity.Principal{}, errors.Join(identity.ErrUnavailable, e)
	}
	return p, nil
}
func (a Accounts) Merchants(ctx context.Context, token string) (identity.Principal, []identity.Merchant, error) {
	id, _, e := a.session(ctx, token)
	if e != nil {
		return identity.Principal{}, nil, e
	}
	out, e := a.directory().MerchantsOf(ctx, AccountIssuer, id)
	return identity.Principal{Issuer: AccountIssuer, Subject: id}, out, e
}

// Invitation lets a person choose the password of their account.
type Invitation struct {
	Email   string    `json:"email"`
	Code    string    `json:"code"`
	Expires time.Time `json:"expires"`
}

// Invite creates an account, or lets an existing one choose a new password. Needs the migration role.
// A current password keeps working until the code is used.
func Invite(ctx context.Context, p *pgxpool.Pool, email string) (Invitation, error) {
	email, ok := Email(email)
	if !ok {
		return Invitation{}, errors.New("invalid email address")
	}
	out := Invitation{Email: email, Code: NewSecret()}
	e := pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		var id string
		if e := tx.QueryRow(ctx, "insert into cufs.accounts(email) values($1) on conflict(email) do update set active=true returning id::text", email).Scan(&id); e != nil {
			return e
		}
		if _, e := tx.Exec(ctx, "update cufs.password_codes set used_at=now() where account_id=$1 and used_at is null", id); e != nil {
			return e
		}
		if e := tx.QueryRow(ctx, "insert into cufs.password_codes(code_hash,account_id,expires_at) values($1,$2,now()+interval '24 hours') returning expires_at", Digest(out.Code), id).Scan(&out.Expires); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, "insert into cufs.account_events(account_id,action) values($1,'account_invited')", id)
		return e
	})
	if e != nil {
		return Invitation{}, failed("invite the account", e)
	}
	return out, nil
}

// Disable ends an account's access everywhere at once. A new invitation enables it again, with a new password.
func Disable(ctx context.Context, p *pgxpool.Pool, email string) error {
	email, _ = Email(email)
	e := pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, "update cufs.accounts set active=false,password_hash=null where email=$1 and active returning id::text", email).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrAccountNotFound
		}
		for _, q := range []string{
			"update cufs.sessions set revoked_at=now() where account_id=$1 and revoked_at is null",
			"update cufs.password_codes set used_at=now() where account_id=$1 and used_at is null",
			"insert into cufs.account_events(account_id,action) values($1,'account_disabled')",
		} {
			if e == nil {
				_, e = tx.Exec(ctx, q, id)
			}
		}
		return e
	})
	if e == nil || errors.Is(e, ErrAccountNotFound) {
		return e
	}
	return failed("disable the account", e)
}
