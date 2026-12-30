package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// confirmWithin is how long a provider may take until it knows the money that it told us about.
const confirmWithin = time.Hour

// ReceiveMessage saves what a provider told us, once, and lets it be handled afterwards. When it returns without an error the message
// is safe, so the provider may forget it. news is false for one that came before.
func (f Financial) ReceiveMessage(ctx context.Context, code string, header http.Header, body []byte) (news bool, e error) {
	from := provider.Find(f.providers(), code).Messages
	if from == nil {
		return false, ErrNotFound
	}
	m, e := from.Read(header, body, f.now())
	if e != nil {
		return false, e
	}
	sum := sha256.Sum256(body)
	var happened *time.Time
	if !m.HappenedAt.IsZero() {
		happened = &m.HappenedAt
	}
	e = pgx.BeginFunc(ctx, f.Pool, func(tx pgx.Tx) error {
		var id string
		if e := tx.QueryRow(ctx, "select id::text,news from cufs.receive_message($1,$2,$3,$4,$5,nullif($6,0),nullif($7,''),$8,$9,$10)",
			code, m.EventID, m.Kind, m.About, string(m.Status), m.AmountMinor, m.Currency, happened, m.SignedAt, hex.EncodeToString(sum[:])).Scan(&id, &news); e != nil {
			return e
		}
		if !news || m.Kind != provider.AboutRequest || f.QueueMessage == nil {
			return nil
		}
		return f.QueueMessage(ctx, tx, id)
	})
	var pg *pgconn.PgError
	if errors.As(e, &pg) {
		switch pg.Code {
		case "CF024":
			e = ErrNotFound
		case "CF023":
			e = ErrConflict
		case "23514", "22P05", "22021": // signed, but not something we can write down
			e = provider.ErrMessage
		}
	}
	return news && e == nil, e
}

// ResolveCredits asks providers about the money they said came in, and books what they confirm. Any number of programs may do this at once.
func (f Financial) ResolveCredits(ctx context.Context) (int, error) {
	type due struct {
		ID, Provider, Reference, Status string
		Amount                          *int64
		Currency                        *string
		Received                        time.Time
		Stopped                         bool
	}
	rows, e := f.Pool.Query(ctx, "select id::text,provider,reference,status,amount_minor,currency,received_at,stopped from cufs.due_credits(20)")
	if e != nil {
		return 0, e
	}
	all, e := pgx.CollectRows(rows, pgx.RowToStructByPos[due])
	if e != nil {
		return 0, e
	}
	var problems []error
	for _, d := range all {
		aside := func(why string) {
			_, e := f.Pool.Exec(ctx, "select cufs.end_message($1,$2,null)", d.ID, why)
			problems = append(problems, e)
		}
		from := provider.Find(f.providers(), d.Provider).Credits
		if d.Stopped {
			aside("provider_stopped")
			continue
		}
		if from == nil {
			continue // a newer release knows it
		}
		ask, cancel := context.WithTimeout(ctx, cardPatience)
		c, found, e := from.Credit(ask, d.Reference)
		cancel()
		if e != nil {
			continue // asked again later; after an hour a person hears of it
		}
		switch {
		case !found:
			if f.now().Sub(d.Received) > confirmWithin {
				aside("not_confirmed")
			}
			continue
		case c.AmountMinor <= 0 || c.AmountMinor > financial.MaxAmountMinor || (d.Amount != nil && *d.Amount != c.AmountMinor):
			aside("wrong_amount")
			continue
		case d.Currency != nil && *d.Currency != c.Currency:
			aside("wrong_currency")
			continue
		}
		var shop, session *string
		e = f.Pool.QueryRow(ctx, "select shop::text,session::text from cufs.credit_target($1,$2)", d.Provider, c.Account).Scan(&shop, &session)
		if errors.Is(e, pgx.ErrNoRows) {
			aside("unknown_account")
			continue
		}
		if e != nil {
			problems = append(problems, e)
			continue
		}
		p := identity.Principal{Issuer: "provider", Subject: d.Provider, TenantID: *shop}
		_, e = f.changing(ctx, p, *session, func(tx pgx.Tx, s *Session) error {
			if s.Currency != c.Currency {
				return errCurrency
			}
			var news bool
			if e := tx.QueryRow(ctx, "select cufs.book_credit($1,$2,$3,$4,$5)", d.ID, *shop, *session, c.AmountMinor, c.Currency).Scan(&news); e != nil || !news {
				return e
			}
			return f.receive(ctx, tx, p, s, c.AmountMinor)
		})
		if errors.Is(e, errCurrency) {
			aside("wrong_currency")
			continue
		}
		problems = append(problems, e)
	}
	return len(all), errors.Join(problems...)
}

var errCurrency = errors.New("money in another currency")

// ProviderMessage is what a provider told us and what became of it. The message itself is not kept, only its digest.
type ProviderMessage struct {
	ID          string     `json:"id"`
	Provider    string     `json:"provider"`
	EventID     string     `json:"event_id"`
	Kind        string     `json:"kind"`
	About       string     `json:"about"`
	Status      string     `json:"status"`
	AmountMinor *string    `json:"amount_minor"`
	Currency    *string    `json:"currency"`
	State       string     `json:"state"`
	Why         *string    `json:"why"`
	Copies      int        `json:"copies"`
	ShopID      *string    `json:"shop_id"`
	Digest      string     `json:"digest"`
	HappenedAt  *time.Time `json:"happened_at"`
	ReceivedAt  time.Time  `json:"received_at"`
	HandledAt   *time.Time `json:"handled_at"`
}

const messageColumns = "select id::text,provider,event_id,kind,about,status,amount_minor::text,currency,state,why,copies,shop_id::text,digest,happened_at,received_at,handled_at from "

func (a Accounts) StaffMessages(ctx context.Context, session, state string) ([]ProviderMessage, error) {
	return staffRows[ProviderMessage](ctx, a, messageColumns+"cufs.staff_messages($1,$2)", Digest(session), state)
}

// ProviderMessages is for the operator command.
func (m Merchants) ProviderMessages(ctx context.Context) ([]ProviderMessage, error) {
	rows, e := m.Pool.Query(ctx, messageColumns+"cufs.message_report('')")
	if e != nil {
		return nil, failed("read the messages of providers", e)
	}
	return pgx.AppendRows([]ProviderMessage{}, rows, pgx.RowToStructByPos[ProviderMessage])
}
