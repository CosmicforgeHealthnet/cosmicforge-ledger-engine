package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

const (
	lookEvery = 10 * time.Minute
	// Lost work is picked up again within minutes, so what stands still for this long needs a person.
	standsStill = time.Hour
)

// Look finds what stands still and tells a person.
type Look struct{}

func (Look) Kind() string                 { return "look_for_trouble_v1" }
func (Look) InsertOpts() river.InsertOpts { return river.InsertOpts{MaxAttempts: 3} }

// AlertWorker writes what it finds to the log, and emails it when there is an address.
type AlertWorker struct {
	river.WorkerDefaults[Look]
	Pool *pgxpool.Pool
	Mail Mailer
	To   string
	// BackupAge is how old the last tested backup may be. Zero means that something else makes the backups.
	BackupAge time.Duration
	Log       *slog.Logger
}

// troubles says what each kind means to the person who reads it.
var troubles = map[string]string{
	"unanswered_payout":     "Refunds and payouts without a final answer",
	"unanswered_settlement": "Settlements without a final answer",
	"unanswered_return":     "Returned payouts without a final answer",
	"not_moving":            "Approved, but nothing happens",
	"plan_needs_attention":  "Plans that could not be fully undone",
	"held_payment":          "Held payments that wait for your decision",
	"failed_job":            "Background jobs that gave up",
	"backup_old":            "Backup is too old",
	"unanswered_payment":    "Card payments without a final answer",
	"provider_down":         "Providers that keep failing",
	"provider_message":      "Messages from providers that nobody could use",
	"proof_ending":          "Proofs that end soon or just ended",
	"key_old":               "The main key is a year old",
	"key_left":              "A replaced main key that was never retired",
}

func (w *AlertWorker) Timeout(*river.Job[Look]) time.Duration { return time.Minute }

func (w *AlertWorker) Work(ctx context.Context, _ *river.Job[Look]) error {
	return pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		var age *time.Duration
		if w.BackupAge > 0 {
			age = &w.BackupAge
		}
		rows, e := tx.Query(ctx, "select kind,how_many,since,examples from cufs.due_alerts($1,$2,$3)", worthALook, standsStill, age)
		if e != nil {
			return e
		}
		m := mail.Message{To: w.To, Subject: "Something needs your attention", Tag: "Needs a person", Tone: "bad",
			Text: "CosmicForge Pay could not solve this by itself. Money that is waiting stays safely held until someone looks at it.",
			Note: "The operations guide says what to do for each of these. You hear about new problems at most once an hour, and once a day while something is still open."}
		var kind string
		var count int64
		var since time.Time
		var examples []string
		if _, e = pgx.ForEachRow(rows, []any{&kind, &count, &since, &examples}, func() error {
			w.Log.Warn("needs a person", "problem", kind, "count", count, "since", since, "examples", examples)
			about := fmt.Sprintf("%d, noticed %s UTC", count, since.UTC().Format("2 Jan 15:04"))
			if kind != "backup_old" {
				about += ": " + strings.Join(examples, ", ")
				if count > int64(len(examples)) {
					about += " and more"
				}
			}
			m.Facts = append(m.Facts, [2]string{troubles[kind], about})
			return nil
		}); e != nil || len(m.Facts) == 0 {
			return e
		}
		if w.To != "" {
			if e = w.Mail.Send(ctx, m); e != nil {
				return e // nothing is marked as told, so the next look tells it
			}
		}
		_, e = tx.Exec(ctx, "select cufs.alerts_told()")
		return e
	})
}
