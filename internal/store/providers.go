package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/banks"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrPending means that a provider has not answered about this payment yet. Until it does, nobody may try again.
	ErrPending = errors.New("the provider has not answered yet")
	// ErrNoProvider means that nobody can do this now. Nothing was sent.
	ErrNoProvider = errors.New("no provider can do this now")
)

// IsPending says that the database refused to decide a payment, because a provider still has it.
func IsPending(e error) bool {
	var pg *pgconn.PgError
	return errors.Is(e, ErrPending) || (errors.As(e, &pg) && pg.Code == "CF027")
}

func digest(v any) string {
	data, _ := json.Marshal(v)
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Routes is the provider.Book of the worker.
type Routes struct{ Pool *pgxpool.Pool }

func one1(e error, code string) (string, error) {
	if errors.Is(e, pgx.ErrNoRows) {
		return "", nil
	}
	return code, e
}
func (b Routes) Take(ctx context.Context, r provider.Request, known []string) (code string, e error) {
	e = b.Pool.QueryRow(ctx, "select provider from cufs.take_provider($1,$2,$3,$4,$5,nullif($6,'')::uuid,null,$7,true,$8,'{}')",
		r.ShopID, r.IdempotencyKey, r.Capability, r.Currency, r.AmountMinor, r.PaymentID, known, digest(r)).Scan(&code)
	return one1(e, code)
}
func (b Routes) Holder(ctx context.Context, r provider.Request) (code string, e error) {
	e = b.Pool.QueryRow(ctx, "select provider from cufs.provider_of($1,$2,$3,$4,$5,nullif($6,'')::uuid,$7)",
		r.ShopID, r.IdempotencyKey, r.Capability, r.Currency, r.AmountMinor, r.PaymentID, digest(r)).Scan(&code)
	return one1(e, code)
}
func (b Routes) Note(ctx context.Context, r provider.Request, code string, sent, problem bool, a provider.Evidence) error {
	_, e := note(ctx, b.Pool, r.ShopID, r.IdempotencyKey, code, sent, problem, a, "")
	return e
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// note writes down an answer in the words of the database. news is false when the request was over already.
func note(ctx context.Context, q querier, shop, key, code string, sent, problem bool, a provider.Evidence, outcome string) (news bool, e error) {
	switch {
	case outcome != "":
	case a.Final(), a.Outcome == provider.NotFound:
		outcome = string(a.Outcome)
	default:
		outcome = string(provider.Unknown)
	}
	reason := []rune(a.Reason)
	e = q.QueryRow(ctx, "select cufs.note_answer($1,$2,$3,$4,$5,$6,$7,$8,$9)", shop, key, code, sent, problem, outcome, a.Reference, string(reason[:min(len(reason), 200)]), digest(a)).Scan(&news)
	return
}

// AccountHolder asks for the name on a bank account. Asking moves no money, so another provider is asked when one does not answer.
func (f Financial) AccountHolder(ctx context.Context, bank banks.Bank, number string) (string, error) {
	rows, e := f.Pool.Query(ctx, "select * from cufs.usable_providers($1,'NGN',1,$2,null)", provider.AccountName, provider.Knows(f.providers(), func(p provider.Provider) bool { return p.Names != nil }))
	if e != nil {
		return "", e
	}
	codes, e := pgx.CollectRows(rows, pgx.RowTo[string])
	if e != nil {
		return "", e
	}
	for _, code := range codes {
		ask, cancel := context.WithTimeout(ctx, 4*time.Second)
		holder, e := provider.Find(f.providers(), code).Names.Holder(ask, bank, number)
		cancel()
		answered := e == nil || errors.Is(e, banks.ErrNotFound) || errors.Is(e, banks.ErrUnavailable)
		if _, x := f.Pool.Exec(ctx, "select cufs.note_health($1,$2,true,$3)", code, provider.AccountName, !answered); x != nil {
			return "", x
		}
		if answered {
			return holder, e
		}
	}
	return "", banks.ErrUnavailable
}

func (f Financial) providers() []provider.Provider {
	if f.Providers != nil {
		return f.Providers
	}
	return provider.Sandbox
}

// ProviderReport is one provider: what it may do, how it is doing, and how much money is with it. It names no shop.
type ProviderReport struct {
	Code          string          `json:"code"`
	Name          string          `json:"name"`
	State         string          `json:"state"`
	Rank          int             `json:"rank"`
	Country       string          `json:"country"`
	AnswersWithin *int            `json:"answers_within_seconds"`
	SettlesAfter  *int            `json:"settles_after_days"`
	Capabilities  json.RawMessage `json:"capabilities"`
	Open          int64           `json:"open_requests"`
	OpenMinor     string          `json:"open_minor"`
	TakenMinor    string          `json:"taken_minor"`
	SentMinor     string          `json:"sent_minor"`
}

const providerColumns = "select code,name,state,rank,country,answers_within_seconds,settles_after_days,capabilities,open,open_minor::text,taken_minor::text,sent_minor::text from "

func (a Accounts) StaffProviders(ctx context.Context, session string) ([]ProviderReport, error) {
	return staffRows[ProviderReport](ctx, a, providerColumns+"cufs.staff_providers($1)", Digest(session))
}

// Providers is for the operator command.
func (m Merchants) Providers(ctx context.Context) ([]ProviderReport, error) {
	rows, e := m.Pool.Query(ctx, providerColumns+"cufs.provider_report()")
	if e != nil {
		return nil, failed("read the providers", e)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ProviderReport])
}

// SetProvider changes who gets new requests. A rank of zero leaves it as it is.
func (m Merchants) SetProvider(ctx context.Context, code, state string, rank int, reason string) error {
	if state != "active" && state != "draining" && state != "stopped" {
		return errors.New("the state is active, draining or stopped")
	}
	if rank < 0 || rank > 1000 || !shortText(reason, 500) {
		return errors.New("give a reason, and a rank from 1 to 1000")
	}
	_, e := m.Pool.Exec(ctx, "select cufs.set_provider($1,$2,nullif($3,0),$4)", code, state, rank, reason)
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF024":
			return errors.New("no provider with that code")
		case "CF028":
			return fmt.Errorf("not stopped, because something still depends on it: %s. Use draining until that is over", pg.Message)
		case "23505":
			return errors.New("another provider has this rank")
		}
	}
	if e != nil {
		return failed("change the provider", e)
	}
	return nil
}
