package store

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cosmicforge-fintech/cufs/internal/password"
	"github.com/jackc/pgx/v5"
)

var (
	ErrBusinessName  = errors.New("a business name has 1 to 120 characters")
	ErrWrongPassword = errors.New("not the password chosen at sign-up")
)

// BusinessName tidies a name that a person typed, or returns false when it cannot be used.
func BusinessName(s string) (string, bool) {
	s = strings.Join(strings.Fields(s), " ")
	ok := s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 120
	for _, r := range s {
		// Invisible characters can make one name look like another.
		ok = ok && (unicode.IsPrint(r) || r == '\u200d')
	}
	return s, ok
}

// SignUp remembers the request and asks the worker to email the person. The outcome and the time it
// takes are the same when the email already has an account. Without a business it opens an account and no shop.
func (a Accounts) SignUp(ctx context.Context, business, email, pass string) error {
	if business != "" {
		var ok bool
		if business, ok = BusinessName(business); !ok {
			return ErrBusinessName
		}
	}
	if e := password.Check(pass, email); e != nil {
		return e
	}
	hash, e := password.Hash(ctx, pass)
	if e != nil {
		return e
	}
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var id string
		if e := tx.QueryRow(ctx, "select cufs.sign_up($1,nullif($2,''),$3)::text", email, business, hash).Scan(&id); e != nil {
			return e
		}
		return a.AnnounceSignUp(ctx, tx, id)
	})
}

// ConfirmSignUp opens the account and shop, and signs the person in. The code proves that the email is
// theirs; the password proves that they are the one who signed up.
func (a Accounts) ConfirmSignUp(ctx context.Context, code, pass, device, browser string) (Account, string, error) {
	var request, email, hash string
	e := a.Pool.QueryRow(ctx, "select id::text,email,password_hash from cufs.open_sign_up($1)", Digest(code)).Scan(&request, &email, &hash)
	if errors.Is(e, pgx.ErrNoRows) {
		return Account{}, "", ErrCodeInvalid
	}
	if e != nil {
		return Account{}, "", e
	}
	ok, e := password.Matches(ctx, pass, hash)
	if e != nil {
		return Account{}, "", e
	}
	if !ok {
		return Account{}, "", ErrWrongPassword
	}
	token := NewSecret()
	var id *string
	e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		if e := tx.QueryRow(ctx, "select cufs.confirm_sign_up($1)::text", Digest(code)).Scan(&id); e != nil {
			return e
		}
		if id == nil {
			return ErrCodeInvalid
		}
		var opened bool
		if e := tx.QueryRow(ctx, "select opened from cufs.open_session($1,$2,$3,$4,$5)", *id, hash, Digest(token), Digest(device), browser).Scan(&opened); e != nil {
			return e
		}
		if !opened {
			return errors.New("new account did not open")
		}
		return nil
	})
	if e != nil {
		return Account{}, "", e
	}
	return account(*id, email), token, nil
}
