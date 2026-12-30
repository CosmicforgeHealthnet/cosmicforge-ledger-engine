package store

import (
	"context"
	"errors"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/password"
	"github.com/jackc/pgx/v5"
)

var (
	ErrAlreadyMember = errors.New("already a member")
	ErrNeedsPassword = errors.New("this person must choose a password")
)

// TeamMember is a colleague as the shop's owner sees them.
type TeamMember struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	Role       string `json:"role"`
	SecondStep string `json:"second_step"` // app or email
}
type TeamInvitation struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	InvitedBy string    `json:"invited_by"`
	Expires   time.Time `json:"expires_at"`
	Expired   bool      `json:"expired"`
}

// Team lists who works in a shop and who is invited. It is empty unless the session is an owner's.
func (a Accounts) Team(ctx context.Context, session, shop string) (members []TeamMember, invited []TeamInvitation, e error) {
	rows, e := a.Pool.Query(ctx, "select id::text,email,role,second_step from cufs.team_members($1,$2)", Digest(session), shop)
	if e != nil {
		return nil, nil, e
	}
	if members, e = pgx.CollectRows(rows, pgx.RowToStructByPos[TeamMember]); e != nil {
		return nil, nil, e
	}
	if rows, e = a.Pool.Query(ctx, "select id::text,email,role,invited_by,expires_at,expired from cufs.team_invitations($1,$2)", Digest(session), shop); e != nil {
		return nil, nil, e
	}
	invited, e = pgx.CollectRows(rows, pgx.RowToStructByPos[TeamInvitation])
	return members, invited, e
}

// refusal turns the database's answer about a team change into an error.
func refusal(status string) error {
	switch status {
	case "done":
		return nil
	case "member":
		return ErrAlreadyMember
	case "last_owner":
		return ErrLastOwner
	case "missing":
		return ErrNotFound
	}
	// Not a verified owner. The API checked this before, so it changed just now.
	return ErrForbidden
}

// InviteMember asks the worker to email a link that puts the person in the shop.
func (a Accounts) InviteMember(ctx context.Context, session, shop, email, role string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var status string
		var id *string
		if e := tx.QueryRow(ctx, "select status,id::text from cufs.invite_member($1,$2,$3,$4)", Digest(session), shop, email, role).Scan(&status, &id); e != nil {
			return e
		}
		if e := refusal(status); e != nil {
			return e
		}
		return a.AnnounceInvitation(ctx, tx, *id)
	})
}
func (a Accounts) CancelInvitation(ctx context.Context, session, shop, id string) error {
	var status string
	if e := a.Pool.QueryRow(ctx, "select cufs.cancel_invitation($1,$2,$3)", Digest(session), shop, id).Scan(&status); e != nil {
		return e
	}
	return refusal(status)
}

// ChangeMember gives a member another role, or with an empty one removes them.
func (a Accounts) ChangeMember(ctx context.Context, session, shop, member, role string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var status string
		var event *string
		if e := tx.QueryRow(ctx, "select status,event::text from cufs.change_member($1,$2,$3,nullif($4,''))", Digest(session), shop, member, role).Scan(&status, &event); e != nil {
			return e
		}
		if e := refusal(status); e != nil || event == nil {
			return e
		}
		return a.AnnounceTeam(ctx, tx, *event)
	})
}

// OpenedInvitation is what the person sees before joining. Known people do not choose a password.
type OpenedInvitation struct {
	Shop  string `json:"shop"`
	Role  string `json:"role"`
	Email string `json:"email"`
	Known bool   `json:"known"`
}

func (a Accounts) OpenInvitation(ctx context.Context, code string) (o OpenedInvitation, e error) {
	e = a.Pool.QueryRow(ctx, "select shop,role,email,known from cufs.open_invitation($1)", Digest(code)).Scan(&o.Shop, &o.Role, &o.Email, &o.Known)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrCodeInvalid
	}
	return o, e
}

// Joined is the outcome of an invitation. Token is set only when the person just chose their first
// password; somebody who has one signs in as usual, because the link alone must not open their account.
type Joined struct {
	Account Account
	Shop    string
	Token   string
}

// AcceptInvitation puts the person in the shop. The code proves that the email is theirs.
func (a Accounts) AcceptInvitation(ctx context.Context, code, pass, device, browser string) (Joined, error) {
	o, e := a.OpenInvitation(ctx, code)
	if e != nil {
		return Joined{}, e
	}
	var hash *string
	if !o.Known {
		if pass == "" {
			return Joined{}, ErrNeedsPassword
		}
		if e = password.Check(pass, o.Email); e != nil {
			return Joined{}, e
		}
		h, e := password.Hash(ctx, pass)
		if e != nil {
			return Joined{}, e
		}
		hash = &h
	}
	var out Joined
	e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var id string
		var created bool
		var event *string
		e := tx.QueryRow(ctx, "select account::text,tenant::text,created,event::text from cufs.accept_invitation($1,$2)", Digest(code), hash).Scan(&id, &out.Shop, &created, &event)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrCodeInvalid
		}
		if e != nil {
			return staffError(e)
		}
		out.Account = account(id, o.Email)
		if event != nil {
			if e = a.AnnounceTeam(ctx, tx, *event); e != nil {
				return e
			}
		}
		if !created {
			return nil
		}
		out.Token = NewSecret()
		var opened bool
		if e = tx.QueryRow(ctx, "select opened from cufs.open_session($1,$2,$3,$4,$5)", id, hash, Digest(out.Token), Digest(device), browser).Scan(&opened); e == nil && !opened {
			e = errors.New("new account did not open")
		}
		return e
	})
	if e != nil {
		return Joined{}, e
	}
	return out, nil
}
