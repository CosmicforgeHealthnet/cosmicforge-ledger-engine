package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// StaffRoles are the jobs of CosmicForge's own people. None of them is a role in a shop.
var StaffRoles = []string{"compliance", "treasury_maker", "treasury_checker", "support", "auditor", "security_admin"}

// LentRoles are what somebody may get for a short time in an emergency. Approving money is not among them.
var LentRoles = []string{"compliance", "treasury_maker", "support", "auditor"}

var (
	ErrNeedsAuthenticator = errors.New("staff need an authenticator app")
	ErrSomebodyElse       = errors.New("somebody else must do this")
	ErrUsedOutside        = errors.New("an account of staff cannot be in a shop or an app, nor the other way round")
	ErrNotRecommended     = errors.New("nobody of compliance recommended this yet")
)

// staffError turns the database's own answers into ours. The rules are there, so that no caller can skip one.
func staffError(e error) error {
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		if known := map[string]error{"CF010": ErrForbidden, "CF011": ErrNotFresh, "CF012": ErrNeedsAuthenticator, "CF013": identity.ErrUnauthenticated, "CF020": ErrUsedOutside,
			"CF022": ErrSomebodyElse, "CF023": ErrConflict, "CF024": ErrNotFound, "CF025": ErrInvalid, "CF026": ErrNotRecommended, "CF028": ErrLastOwner}[pg.Code]; known != nil {
			return known
		}
	}
	return e
}

func staffRows[T any](ctx context.Context, a Accounts, sql string, args ...any) ([]T, error) {
	rows, e := a.Pool.Query(ctx, sql, args...)
	if e != nil {
		return nil, staffError(e)
	}
	out, e := pgx.AppendRows([]T{}, rows, pgx.RowToStructByPos[T])
	return out, staffError(e)
}
func (a Accounts) staffDo(ctx context.Context, sql string, args ...any) error {
	_, e := a.Pool.Exec(ctx, sql, args...)
	return staffError(e)
}

// StaffMe is a signed-in person of CosmicForge. Needs says what is missing before they may do anything: authenticator, second_step or nothing.
type StaffMe struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Role  string   `json:"role"`
	Roles []string `json:"roles"`
	Needs string   `json:"needs"`
}

func (a Accounts) StaffMe(ctx context.Context, session string) (out StaffMe, e error) {
	if e = one(&out)(staffRows[StaffMe](ctx, a, "select id::text,name,role,roles,needs from cufs.staff_me($1)", Digest(session))); errors.Is(e, ErrNotFound) {
		e = ErrForbidden
	}
	return
}

// StaffCase is a payment or payout that waits for a person of CosmicForge, or did.
type StaffCase struct {
	ShopID        string     `json:"merchant_id"`
	Shop          string     `json:"shop"`
	RequestID     string     `json:"request_id"`
	Kind          string     `json:"kind"`
	Reference     string     `json:"reference"`
	Amount        string     `json:"amount_minor"`
	Currency      string     `json:"currency"`
	Reason        string     `json:"reason"`
	Recipient     string     `json:"recipient"`
	Why           string     `json:"why"`
	Since         time.Time  `json:"since"`
	State         string     `json:"state"`
	RequestState  string     `json:"request_state"`
	OwnerID       *string    `json:"owner_id"`
	Owner         *string    `json:"owner"`
	Priority      string     `json:"priority"`
	RecommendedBy *string    `json:"recommended_by_id"`
	Recommended   *string    `json:"recommended_by"`
	DecidedBy     *string    `json:"decided_by"`
	Decision      *string    `json:"decision_reason"`
	DecidedAt     *time.Time `json:"decided_at"`
}

const staffCaseColumns = `select shop_id::text,shop,request_id::text,kind,reference,amount_minor::text,currency,reason,recipient,why,since,state,request_state,owner_id::text,owner,priority,
 recommended_by::text,recommended_name,decided_by,decision_reason,decided_at from `

// StaffCases lists what waits in every shop: the most urgent first, then the oldest.
func (a Accounts) StaffCases(ctx context.Context, session string, limit, offset int) ([]StaffCase, int, error) {
	all, e := staffRows[StaffCase](ctx, a, staffCaseColumns+"cufs.staff_cases($1) order by case priority when 'high' then 1 when 'normal' then 2 else 3 end,since,request_id", Digest(session))
	if e != nil {
		return nil, 0, e
	}
	from := min(offset, len(all))
	return all[from:min(from+limit, len(all))], len(all), nil
}

// CaseStep is something that staff did with a case.
type CaseStep struct {
	At     time.Time `json:"at"`
	Who    string    `json:"who"`
	Action string    `json:"action"`
	Note   *string   `json:"note"`
}

func (a Accounts) StaffCase(ctx context.Context, session, shop, request string) (out StaffCase, history []CaseStep, e error) {
	if e = one(&out)(staffRows[StaffCase](ctx, a, staffCaseColumns+"cufs.staff_case($1,$2,$3)", Digest(session), shop, request)); e != nil {
		return
	}
	history, e = staffRows[CaseStep](ctx, a, "select at,who,action,note from cufs.staff_case_history($1,$2,$3)", Digest(session), shop, request)
	return
}

// CaseActions are what can be done with a case. The first ones only organise the work.
var CaseActions = []string{"take", "release", "note", "priority", "recommend", "return", "allow", "stop"}

func (a Accounts) StaffCaseAct(ctx context.Context, session, shop, request, action, note string) error {
	if !slices.Contains(CaseActions, action) || (note != "" && !shortText(note, 500)) {
		return ErrInvalid
	}
	return a.staffDo(ctx, "select cufs.staff_case_act($1,$2,$3,$4,nullif($5,''))", Digest(session), shop, request, action, note)
}

// StaffMember is somebody who works at CosmicForge.
type StaffMember struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Email         string    `json:"email"`
	Role          string    `json:"role"`
	Active        bool      `json:"active"`
	Authenticator bool      `json:"authenticator"`
	CreatedAt     time.Time `json:"created_at"`
}

func (a Accounts) Staff(ctx context.Context, session string) ([]StaffMember, error) {
	return staffRows[StaffMember](ctx, a, "select id::text,name,email,role,active,authenticator,created_at from cufs.staff_list($1)", Digest(session))
}

// NewStaff is somebody to add, or whose name or role changes.
type NewStaff struct {
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	Reason string `json:"reason"`
}

func (n *NewStaff) valid() bool {
	email, ok := Email(n.Email)
	n.Email = email
	return ok && shortText(n.Name, 60) && !strings.ContainsFunc(n.Name, unicode.IsControl) && slices.Contains(StaffRoles, n.Role) && shortText(n.Reason, 500)
}

// PutStaff adds or changes a person. Somebody without a password gets an email to choose one.
func (a Accounts) PutStaff(ctx context.Context, session string, in NewStaff) (id string, e error) {
	if !in.valid() {
		return "", ErrInvalid
	}
	e = pgx.BeginFunc(ctx, a.Pool, func(tx pgx.Tx) error {
		var invite bool
		if e := tx.QueryRow(ctx, "select id::text,invite from cufs.staff_put($1,$2,$3,$4,$5)", Digest(session), in.Email, in.Name, in.Role, in.Reason).Scan(&id, &invite); e != nil || !invite {
			return e
		}
		var event string
		if e := tx.QueryRow(ctx, "select cufs.request_password($1)::text", in.Email).Scan(&event); e != nil {
			return e
		}
		return a.Announce(ctx, tx, event)
	})
	return id, staffError(e)
}
func (a Accounts) StopStaff(ctx context.Context, session, id, reason string) error {
	if !shortText(reason, 500) {
		return ErrInvalid
	}
	return a.staffDo(ctx, "select cufs.staff_stop($1,$2,$3)", Digest(session), id, reason)
}

// Emergency is a role that somebody has for a short time.
type Emergency struct {
	ID         string     `json:"id"`
	StaffID    string     `json:"staff_id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Reason     string     `json:"reason"`
	GivenBy    string     `json:"given_by"`
	GivenAt    time.Time  `json:"given_at"`
	EndsAt     time.Time  `json:"ends_at"`
	State      string     `json:"state"`
	ReviewedBy *string    `json:"reviewed_by"`
	Review     *string    `json:"review"`
	ReviewedAt *time.Time `json:"reviewed_at"`
}

// NewEmergency asks for a role for 15 minutes to 4 hours.
type NewEmergency struct {
	StaffID string `json:"staff_id"`
	Role    string `json:"role"`
	Minutes int    `json:"minutes"`
	Reason  string `json:"reason"`
}

func (a Accounts) Emergencies(ctx context.Context, session string) ([]Emergency, error) {
	return staffRows[Emergency](ctx, a, "select id::text,staff_id::text,name,role,reason,given_by,given_at,ends_at,state,reviewed_by,review,reviewed_at from cufs.staff_lends($1)", Digest(session))
}
func (a Accounts) GiveEmergency(ctx context.Context, session string, in NewEmergency) (id string, e error) {
	if !uuid.MatchString(in.StaffID) || !slices.Contains(LentRoles, in.Role) || in.Minutes < 15 || in.Minutes > 240 || !shortText(in.Reason, 500) {
		return "", ErrInvalid
	}
	e = a.Pool.QueryRow(ctx, "select cufs.staff_lend($1,$2,$3,$4,$5)::text", Digest(session), in.StaffID, in.Role, in.Minutes, in.Reason).Scan(&id)
	return id, staffError(e)
}
func (a Accounts) EndEmergency(ctx context.Context, session, id string) error {
	return a.staffDo(ctx, "select cufs.staff_lend_end($1,$2)", Digest(session), id)
}
func (a Accounts) ReviewEmergency(ctx context.Context, session, id, review string) error {
	if !shortText(review, 500) {
		return ErrInvalid
	}
	return a.staffDo(ctx, "select cufs.staff_lend_review($1,$2,$3)", Digest(session), id, review)
}

// StaffAct is one line of the record of what staff did.
type StaffAct struct {
	At      time.Time `json:"at"`
	StaffID *string   `json:"staff_id"`
	Who     string    `json:"who"`
	Action  string    `json:"action"`
	ShopID  *string   `json:"merchant_id"`
	About   *string   `json:"about"`
	Note    *string   `json:"note"`
	Total   int       `json:"-"`
}

// StaffLogFilter narrows the record. From and To are days in Lagos, both included.
type StaffLogFilter struct {
	Staff, About, Shop, From, To string
	Limit, Offset                int
}

func (a Accounts) StaffLog(ctx context.Context, session string, f StaffLogFilter) (out []StaffAct, total int, e error) {
	out, e = staffRows[StaffAct](ctx, a, `select at,staff_id::text,who,action,shop_id::text,about::text,note,total::int from cufs.staff_log($1,nullif($2,'')::uuid,nullif($3,'')::uuid,nullif($4,'')::uuid,
 nullif($5,'')::date::timestamp at time zone 'Africa/Lagos',(nullif($6,'')::date+1)::timestamp at time zone 'Africa/Lagos',$7,$8)`, Digest(session), f.Staff, f.About, f.Shop, f.From, f.To, f.Limit, f.Offset)
	if len(out) > 0 {
		total = out[0].Total
	}
	return
}

// PutStaff is for the operator command: it makes the first security admin, who adds everybody else.
func (m Merchants) PutStaff(ctx context.Context, in NewStaff) (out Invitation, e error) {
	if !in.valid() {
		return out, errors.New("give an email, a name of up to 60 characters, a reason, and one of these roles: " + strings.Join(StaffRoles, ", "))
	}
	var id string
	var invite bool
	if e = staffError(m.Pool.QueryRow(ctx, "select id::text,invite from cufs.put_staff(null,$1,$2,$3,$4)", in.Email, in.Name, in.Role, in.Reason).Scan(&id, &invite)); errors.Is(e, ErrUsedOutside) {
		return out, e
	} else if e != nil {
		return out, failed("set the staff member", e)
	}
	if invite {
		return Invite(ctx, m.Pool, in.Email)
	}
	return Invitation{Email: in.Email}, nil
}

// StopStaff is for the operator command, when no security admin can do it.
func (m Merchants) StopStaff(ctx context.Context, email, reason string) error {
	email, _ = Email(email)
	if !shortText(reason, 500) {
		return errors.New("give a reason")
	}
	_, e := m.Pool.Exec(ctx, "select cufs.end_staff(null,(select s.id from cufs.staff s join cufs.accounts a on a.id=s.id where a.email=$1),$2)", email, reason)
	if e = staffError(e); errors.Is(e, ErrNotFound) {
		return errors.New("no active staff member with that email")
	} else if e != nil {
		return failed("stop the staff member", e)
	}
	return nil
}
