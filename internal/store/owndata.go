package store

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
)

// MyData is everything we hold about the person of a session. Making it is recorded, and they are told.
func (a Accounts) MyData(ctx context.Context, session string) (out json.RawMessage, e error) {
	e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var event string
		if e := tx.QueryRow(ctx, "select data,event::text from cufs.my_data($1)", Digest(session)).Scan(&out, &event); e != nil {
			return staffError(e)
		}
		return a.Announce(ctx, tx, event)
	})
	return
}

// ChangeEmail asks the worker to write to the new address. The outcome is the same when it has an account already.
func (a Accounts) ChangeEmail(ctx context.Context, session, email string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var id string
		if e := tx.QueryRow(ctx, "select cufs.request_email_change($1,$2)::text", Digest(session), email).Scan(&id); e != nil {
			return staffError(e)
		}
		return a.AnnounceMail(ctx, tx, id)
	})
}

// ConfirmEmail uses the emailed code, in a session of the account that asked. Every other session ends.
func (a Accounts) ConfirmEmail(ctx context.Context, session, code string) (email string, e error) {
	e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var event, mail string
		e := tx.QueryRow(ctx, "select email,event::text,mail::text from cufs.confirm_email_change($1,$2)", Digest(session), Digest(code)).Scan(&email, &event, &mail)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrCodeInvalid
		}
		if e != nil {
			return e
		}
		if e = a.Announce(ctx, tx, event); e != nil {
			return e
		}
		return a.AnnounceMail(ctx, tx, mail)
	})
	return
}

// CloseAccount removes who a person is, for good. Their email must be typed again, so that nobody does it by mistake.
func (a Accounts) CloseAccount(ctx context.Context, session, email string) error {
	return pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var mail string
		var team []string
		if e := tx.QueryRow(ctx, "select mail::text,team::text[] from cufs.close_account($1,$2)", Digest(session), email).Scan(&mail, &team); e != nil {
			return staffError(e)
		}
		for _, id := range team {
			if e := a.AnnounceTeam(ctx, tx, id); e != nil {
				return e
			}
		}
		return a.AnnounceMail(ctx, tx, mail)
	})
}

// Proof is what somebody checked about a person or a shop, until when it counts, and where the paper is. It is never the paper itself.
type Proof struct {
	ID             string     `json:"id"`
	ShopID         *string    `json:"merchant_id"`
	AppPersonID    *string    `json:"app_person_id"`
	About          string     `json:"about"`
	Kind           string     `json:"kind"`
	Source         string     `json:"source"`
	SourceRef      string     `json:"source_ref"`
	Digest         *string    `json:"digest"`
	IssuedOn       string     `json:"issued_on"`
	EndsOn         string     `json:"ends_on"`
	State          string     `json:"state"`
	RecordedBy     string     `json:"recorded_by"`
	RecordedAt     time.Time  `json:"recorded_at"`
	ConfirmedBy    *string    `json:"confirmed_by"`
	ConfirmedAt    *time.Time `json:"confirmed_at"`
	WithdrawnBy    *string    `json:"withdrawn_by"`
	WithdrawReason *string    `json:"withdraw_reason"`
	WithdrawnAt    *time.Time `json:"withdrawn_at"`
}

var (
	proofStates    = []string{"", "waiting", "valid", "ended", "withdrawn"}
	personProofs   = []string{"identity", "address", "face", "licence"}
	shopProofs     = []string{"company", "owners", "address", "licence", "bank_account"}
	proofReference = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,100}$`)
	proofDigest    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Proofs lists the newest 500, of one shop or in one state when asked.
func (a Accounts) Proofs(ctx context.Context, session, shop, state string) ([]Proof, error) {
	if (shop != "" && !financial.ValidID(shop)) || !slices.Contains(proofStates, state) {
		return nil, ErrInvalid
	}
	return staffRows[Proof](ctx, a, `select id::text,shop_id::text,app_person_id::text,about,kind,source,source_ref,digest,issued_on,ends_on,state,recorded_by,recorded_at,
 confirmed_by,confirmed_at,withdrawn_by,withdraw_reason,withdrawn_at from cufs.staff_proofs($1,nullif($2,'')::uuid,$3)`, Digest(session), shop, state)
}

// NewProof is about exactly one of a shop, the account with an email address, or a person of an app.
type NewProof struct {
	ShopID      string `json:"merchant_id"`
	Email       string `json:"email"`
	AppPersonID string `json:"app_person_id"`
	Kind        string `json:"kind"`
	Source      string `json:"source"`
	SourceRef   string `json:"source_ref"`
	Digest      string `json:"digest"`
	IssuedOn    string `json:"issued_on"`
	EndsOn      string `json:"ends_on"`
}

func (n *NewProof) valid() bool {
	kinds, given := personProofs, 0
	for _, v := range []string{n.ShopID, n.Email, n.AppPersonID} {
		if v != "" {
			given++
		}
	}
	if n.ShopID != "" {
		kinds = shopProofs
	}
	if n.Email != "" {
		var ok bool
		if n.Email, ok = Email(n.Email); !ok {
			return false
		}
	}
	issued, e1 := time.Parse(time.DateOnly, n.IssuedOn)
	ends, e2 := time.Parse(time.DateOnly, n.EndsOn)
	return given == 1 && slices.Contains(kinds, n.Kind) && (n.ShopID == "" || financial.ValidID(n.ShopID)) && (n.AppPersonID == "" || financial.ValidID(n.AppPersonID)) &&
		shortText(n.Source, 100) && strings.TrimSpace(n.Source) == n.Source && proofReference.MatchString(n.SourceRef) && (n.Digest == "" || proofDigest.MatchString(n.Digest)) &&
		e1 == nil && e2 == nil && issued.Year() >= 1900 && !ends.Before(issued) && ends.Sub(issued) <= 3660*24*time.Hour
}

// RecordProof writes a proof down. It counts once somebody else of compliance confirmed it.
func (a Accounts) RecordProof(ctx context.Context, session string, n NewProof) (id string, e error) {
	if !n.valid() {
		return "", ErrInvalid
	}
	e = staffError(a.Pool.QueryRow(ctx, `select cufs.staff_proof_add($1,nullif($2,'')::uuid,nullif($3,''),nullif($4,'')::uuid,$5,$6,$7,nullif($8,''),$9::text::date,$10::text::date)::text`,
		Digest(session), n.ShopID, n.Email, n.AppPersonID, n.Kind, n.Source, n.SourceRef, n.Digest, n.IssuedOn, n.EndsOn).Scan(&id))
	return
}
func (a Accounts) ConfirmProof(ctx context.Context, session, id string) error {
	return a.staffDo(ctx, "select cufs.staff_proof_act($1,$2,'confirm',null)", Digest(session), id)
}
func (a Accounts) WithdrawProof(ctx context.Context, session, id, reason string) error {
	if !shortText(reason, 500) {
		return ErrInvalid
	}
	return a.staffDo(ctx, "select cufs.staff_proof_act($1,$2,'withdraw',$3)", Digest(session), id, reason)
}

// ShopProof is what a shop sees of a proof about itself.
type ShopProof struct {
	Kind     string `json:"kind"`
	Source   string `json:"source"`
	IssuedOn string `json:"issued_on"`
	EndsOn   string `json:"ends_on"`
	State    string `json:"state"`
}

func (f Financial) ShopProofs(ctx context.Context, p identity.Principal) ([]ShopProof, error) {
	rows, e := f.Pool.Query(ctx, "select kind,source,issued_on,ends_on,state from cufs.shop_proofs($1)", p.TenantID)
	if e != nil {
		return nil, e
	}
	return pgx.AppendRows([]ShopProof{}, rows, pgx.RowToStructByPos[ShopProof])
}
