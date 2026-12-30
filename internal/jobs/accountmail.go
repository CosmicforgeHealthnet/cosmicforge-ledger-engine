package jobs

import (
	"context"
	"errors"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// AccountMail writes to an address that is not the account's yet, or was until now.
type AccountMail struct {
	ID string `json:"id"`
}

func (AccountMail) Kind() string { return "account_mail_v1" }
func (AccountMail) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

type AccountMailWorker struct {
	river.WorkerDefaults[AccountMail]
	Pool   *pgxpool.Pool
	Mail   Mailer
	WebURL string
}

func (w *AccountMailWorker) Work(ctx context.Context, j *river.Job[AccountMail]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid email"))
	}
	var kind, to string
	e := w.Pool.QueryRow(ctx, "select kind,email from cufs.account_mail($1)", j.Args.ID).Scan(&kind, &to)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // used, replaced or too old
	}
	if e != nil {
		return e
	}
	m := mail.Message{To: to, Tag: "Account", Key: kind + "-" + j.Args.ID}
	switch kind {
	case "confirm_email":
		// The code exists only in this function and in the email. Earlier ones keep working, in case they did arrive.
		code := store.NewSecret()
		var allowed bool
		if e = w.Pool.QueryRow(ctx, "select cufs.email_change_code($1,$2)", j.Args.ID, store.Digest(code)).Scan(&allowed); e != nil || !allowed {
			return e
		}
		m.Subject, m.Button, m.Link = "Confirm your new email", "Use this email", w.WebURL+"/confirm-email#code="+code
		m.Text = "Someone asked to use this email address for their CosmicForge Pay account. Open the link in the browser where you are signed in."
		m.Note = "The link works once, for 1 hour. If you did not ask for it, ignore this email: nothing will change."
		m.Key += "-" + code[:8]
	case "email_in_use":
		m.Subject, m.Button, m.Link = "This email already has an account", "Sign in", w.WebURL+"/login"
		m.Text = "Someone asked to use this email address for another CosmicForge Pay account, but it already has one of its own. Nothing has changed."
		m.Note = "If that was you, close the account of this address first, or choose another address. If it was not you, there is nothing to do."
	case "email_changed":
		m.Subject, m.Tone = "Your account uses another email now", "waiting"
		m.Text = "Your CosmicForge Pay account no longer uses this email address. You sign in with the new one from now on, and get every message there."
		m.Note = "If you did not do this, someone else is in your account: contact CosmicForge at once."
	case "account_closed":
		m.Subject = "Your account is closed"
		m.Text = "Your CosmicForge Pay account is closed, and we removed your email address, password, devices and messages. Records of money stay, without your name."
		m.Note = "If you did not do this, contact CosmicForge at once. You can open a new account with this address at any time."
	default:
		return river.JobCancel(telemetry.SafeError("unknown email"))
	}
	return outcome(j.JobRow, w.Mail.Send(ctx, m))
}
