package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrCodeWrong = errors.New("wrong second-step code")
	ErrCodeEnded = errors.New("second step expired, used or tried too often")
	ErrNotFresh  = errors.New("needs a recent second step")
)

// trusted is the method of a device that needs no code.
const trusted = "trusted"

// Step is what a person must still do. Token names the challenge and gives nothing without the code.
type Step struct {
	Method string `json:"method"` // app or email
	Token  string `json:"challenge"`
}

// Guess is a try that has been counted and may now be checked.
type Guess struct {
	Account                  string
	token, challenge, method string
	secret                   []byte
	last                     int64
}

// challenge starts one with the given query, whose first value is the challenge's token, and queues its
// email when it needs one. The method is "trusted" when this device needs no code.
func (a Accounts) challenge(ctx context.Context, query string, args ...any) (Step, error) {
	s := Step{Token: NewSecret()}
	e := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var id *string
		if e := tx.QueryRow(ctx, query, append([]any{Digest(s.Token)}, args...)...).Scan(&s.Method, &id); e != nil {
			return e
		}
		if s.Method != "email" {
			return nil
		}
		return a.AnnounceCode(ctx, tx, *id)
	})
	return s, e
}

// BeginConfirm asks a signed-in person for a second step before something important.
func (a Accounts) BeginConfirm(ctx context.Context, session string) (Step, error) {
	s, e := a.challenge(ctx, "select method,challenge::text from cufs.begin_confirm($1,$2)", Digest(session))
	if errors.Is(e, pgx.ErrNoRows) {
		return Step{}, ErrCodeEnded
	}
	return s, e
}

// Try counts one try. Call Finish with the result.
func (a Accounts) Try(ctx context.Context, token string) (Guess, error) {
	g := Guess{token: token}
	var last *int64
	e := a.Pool.QueryRow(ctx, "select id::text,account::text,method,secret,last_step from cufs.try_challenge($1)", Digest(token)).Scan(&g.challenge, &g.Account, &g.method, &g.secret, &last)
	if errors.Is(e, pgx.ErrNoRows) {
		return g, ErrCodeEnded
	}
	if last != nil {
		g.last = *last
	}
	return g, e
}

// Device is the browser in which a second step is done.
type Device struct {
	Value, Browser string
	Trust          bool
}

// Finish checks the code. For a sign-in it opens the session whose new token is given; otherwise it marks
// the existing session as freshly confirmed.
func (a Accounts) Finish(ctx context.Context, g Guess, typed, session string, d Device) (Account, error) {
	code, backup := secondstep.Clean(typed)
	var step *int64
	hashes := []*string{nil}
	ok := false
	switch {
	case g.method == "email":
		ok = a.Steps.IsEmailCode(g.challenge, code)
	case backup:
		hashes = nil
		for _, h := range a.Steps.BackupHashes(g.Account, code) {
			hashes = append(hashes, &h)
		}
		ok = true // the database knows whether one of them exists
	default:
		secret, e := a.Steps.Open(g.Account, g.secret)
		if e != nil {
			return Account{}, e
		}
		var n int64
		n, ok = secondstep.Match(secret, code, time.Now(), g.last)
		step = &n
	}
	for _, hash := range hashes {
		if !ok {
			break
		}
		var who Account
		e := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
			var alerts []string
			var done bool
			var id, email *string
			if e := tx.QueryRow(ctx, "select ok,account::text,email,alerts::text[] from cufs.finish_challenge($1,$2,$3,$4,$5,$6,$7)",
				Digest(g.token), step, hash, Digest(session), Digest(d.Value), d.Browser, d.Trust).Scan(&done, &id, &email, &alerts); e != nil {
				return e
			}
			if !done {
				return ErrCodeWrong // undoes everything
			}
			who = account(*id, *email)
			for _, event := range alerts {
				if e := a.Announce(ctx, tx, event); e != nil {
					return e
				}
			}
			return nil
		})
		if !errors.Is(e, ErrCodeWrong) {
			return who, e
		}
	}
	e := pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var event *string
		if e := tx.QueryRow(ctx, "select cufs.fail_challenge($1,$2)::text", Digest(g.token), d.Browser).Scan(&event); e != nil || event == nil {
			return e
		}
		return a.Announce(ctx, tx, *event)
	})
	if e != nil {
		return Account{}, e
	}
	return Account{}, ErrCodeWrong
}

// SendAgain emails the code of an open challenge once more.
func (a Accounts) SendAgain(ctx context.Context, token string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var id *string
		if e := tx.QueryRow(ctx, "select cufs.challenge_again($1)::text", Digest(token)).Scan(&id); e != nil {
			return e
		}
		if id == nil {
			return ErrCodeEnded
		}
		return a.AnnounceCode(ctx, tx, *id)
	})
}

// Security is how an account is protected.
type Security struct {
	Method      string     `json:"method"`
	Since       *time.Time `json:"since,omitempty"`
	BackupCodes int        `json:"backup_codes"`
	// RenewCodes says that the backup codes will stop working, because the key that they need is being replaced.
	RenewCodes bool `json:"renew_backup_codes"`
}

func (a Accounts) Security(ctx context.Context, id string) (s Security, e error) {
	e = a.Pool.QueryRow(ctx, "select method,since,backup_codes,coalesce(cufs.old_backup_codes($1,$2),false) from cufs.second_step_state($1)", id, a.Steps.ID()).Scan(&s.Method, &s.Since, &s.BackupCodes, &s.RenewCodes)
	return s, e
}

// StartAuthenticator returns a new secret. The old one keeps working until the new one is confirmed.
func (a Accounts) StartAuthenticator(ctx context.Context, session, id string) ([]byte, error) {
	secret := secondstep.NewSecret()
	sealed, e := a.Steps.Seal(id, secret)
	if e != nil {
		return nil, e
	}
	return secret, a.allowed(ctx, session, "mark_authenticator", "select cufs.start_authenticator($1,$2)", Digest(session), sealed)
}

// ConfirmAuthenticator switches to the new app once it shows a correct code, and returns the backup codes.
func (a Accounts) ConfirmAuthenticator(ctx context.Context, session, id, typed string) ([]string, error) {
	var pending string
	var sealed []byte
	e := a.Pool.QueryRow(ctx, "select id::text,secret from cufs.pending_authenticator($1)", Digest(session)).Scan(&pending, &sealed)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, ErrCodeEnded
	}
	if e != nil {
		return nil, e
	}
	secret, e := a.Steps.Open(id, sealed)
	if e != nil {
		return nil, e
	}
	code, _ := secondstep.Clean(typed)
	step, ok := secondstep.Match(secret, code, time.Now(), 0)
	if !ok {
		return nil, ErrCodeWrong
	}
	codes, hashes := a.Steps.NewBackupCodes(id)
	return codes, a.announced(ctx, ErrCodeEnded, session, "select cufs.confirm_authenticator($1,$2,$3,$4)::text", Digest(session), pending, step, hashes)
}
func (a Accounts) RemoveAuthenticator(ctx context.Context, session string) error {
	return a.announced(ctx, ErrNotFresh, "", "select cufs.remove_authenticator($1)::text", Digest(session))
}
func (a Accounts) NewBackupCodes(ctx context.Context, session, id string) ([]string, error) {
	codes, hashes := a.Steps.NewBackupCodes(id)
	return codes, a.allowed(ctx, session, "mark_backup_codes", "select cufs.new_backup_codes($1,$2)", Digest(session), hashes)
}

// mark writes down which key made what this session just made.
func (a Accounts) mark(ctx context.Context, tx pgx.Tx, what, session string) error {
	if a.Steps.ID() == "" {
		return nil
	}
	_, e := tx.Exec(ctx, "select cufs."+what+"($1,$2)", Digest(session), a.Steps.ID())
	return e
}

// allowed runs a change that tells whether the session was fresh enough for it, and marks what it made.
func (a Accounts) allowed(ctx context.Context, session, mark, query string, args ...any) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var ok bool
		if e := tx.QueryRow(ctx, query, args...).Scan(&ok); e != nil {
			return e
		}
		if !ok {
			return ErrNotFresh
		}
		return a.mark(ctx, tx, mark, session)
	})
}

// announced runs a change that returns its event, or nothing when it was refused. A session is given when it made backup codes.
func (a Accounts) announced(ctx context.Context, refused error, session, query string, args ...any) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var event *string
		if e := tx.QueryRow(ctx, query, args...).Scan(&event); e != nil {
			return e
		}
		if event == nil {
			return refused
		}
		if session != "" {
			if e := a.mark(ctx, tx, "mark_backup_codes", session); e != nil {
				return e
			}
		}
		return a.Announce(ctx, tx, *event)
	})
}

// ResetSecondStep is for someone who lost both the phone and the backup codes. Codes then come by email.
// Needs the migration role. Check who is asking before using it.
func ResetSecondStep(ctx context.Context, p *pgxpool.Pool, email string) error {
	email, _ = Email(email)
	e := pgx.BeginFunc(ctx, p, func(tx pgx.Tx) error {
		var id string
		e := tx.QueryRow(ctx, "select id::text from cufs.accounts where email=$1 and active for update", email).Scan(&id)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrAccountNotFound
		}
		for _, q := range []string{
			"delete from cufs.authenticators where account_id=$1",
			"delete from cufs.backup_codes where account_id=$1",
			"update cufs.sessions set revoked_at=now() where account_id=$1 and revoked_at is null",
			"insert into cufs.account_events(account_id,action) values($1,'second_step_reset')",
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
	return failed("reset the second step", e)
}
