package jobs

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const (
	// emailQueue keeps slow email away from the jobs that record events.
	emailQueue = "email"
	// patience is how long an email may wait for the provider. It stays under the 24 hours in which
	// the provider recognises a repeated message.
	patience = 20 * time.Hour
)

// Mailer sends one message; mail.Sender in the real worker.
type Mailer interface {
	Send(context.Context, mail.Message) error
}

// AccountEvent announces something about an account: a requested or changed password, or a new device.
type AccountEvent struct {
	ID string `json:"id"`
}

func (AccountEvent) Kind() string { return "account_event_v1" }
func (AccountEvent) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

// Email sends one stored notification.
type Email struct {
	NotificationID string `json:"notification_id"`
}

func (Email) Kind() string { return "notification_email_v1" }
func (Email) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

type CleanUp struct{}

func (CleanUp) Kind() string { return "clean_up_v1" }

type AccountWorker struct {
	river.WorkerDefaults[AccountEvent]
	Pool *pgxpool.Pool
	Mail Mailer
	// WebURL is the address of the web app, for links.
	WebURL string
	Queue  *river.Client[pgx.Tx]
}

func (w *AccountWorker) Work(ctx context.Context, j *river.Job[AccountEvent]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid event"))
	}
	var action, email string
	e := w.Pool.QueryRow(ctx, "select action,email from cufs.account_notice($1)", j.Args.ID).Scan(&action, &email)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // no such account, or it was disabled: there is nobody to tell
	}
	if e != nil {
		return e
	}
	if action != "password_requested" {
		return pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
			var id *string
			if e := tx.QueryRow(ctx, "select cufs.notify_account($1)::text", j.Args.ID).Scan(&id); e != nil || id == nil {
				return e
			}
			_, e := w.Queue.InsertTx(ctx, tx, Email{NotificationID: *id}, nil)
			return e
		})
	}
	// The code exists only in this function and in the email. Each try makes a new one.
	code := store.NewSecret()
	var allowed bool
	if e = w.Pool.QueryRow(ctx, "select cufs.email_password_code($1,$2)", j.Args.ID, store.Digest(code)).Scan(&allowed); e != nil || !allowed {
		return e
	}
	return outcome(j.JobRow, w.Mail.Send(ctx, mail.Message{
		To: email, Subject: "Choose a new password", Button: "Choose a new password", Link: w.WebURL + "/set-password#code=" + code,
		Text: "You asked for a new password. Use the button to choose one.", Tag: "Account",
		Note: "The link works once, for 1 hour. If you did not ask for it, ignore this email: your password stays the same.",
		Key:  "password-" + j.Args.ID + "-" + strconv.FormatInt(j.ID, 10) + "-" + code[:8],
	}))
}

// SignUp emails a person who wants an account.
type SignUp struct {
	ID string `json:"id"`
}

func (SignUp) Kind() string { return "sign_up_v1" }
func (SignUp) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

type SignUpWorker struct {
	river.WorkerDefaults[SignUp]
	Pool   *pgxpool.Pool
	Mail   Mailer
	WebURL string
}

func (w *SignUpWorker) Work(ctx context.Context, j *river.Job[SignUp]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid sign-up"))
	}
	var email string
	var known bool
	e := w.Pool.QueryRow(ctx, "select email,known from cufs.sign_up_notice($1)", j.Args.ID).Scan(&email, &known)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // already confirmed, too old, or a disabled account
	}
	if e != nil {
		return e
	}
	if known {
		return outcome(j.JobRow, w.Mail.Send(ctx, mail.Message{
			To: email, Subject: "You already have an account", Tag: "Account", Button: "Sign in", Link: w.WebURL + "/login", Key: "known-" + j.Args.ID,
			Text: "Someone tried to create a CosmicForge Pay account with this email address, but it already has one.",
			Note: "If that was you, sign in, or choose \"Forgot password?\" on the sign-in page. If it was not you, there is nothing to do.",
		}))
	}
	// The code exists only in this function and in the email. Earlier ones keep working, in case they did arrive.
	code := store.NewSecret()
	var allowed bool
	if e = w.Pool.QueryRow(ctx, "select cufs.email_sign_up_code($1,$2)", j.Args.ID, store.Digest(code)).Scan(&allowed); e != nil || !allowed {
		return e
	}
	// The business name stays out of the email: anyone can type anything there, for any address.
	return outcome(j.JobRow, w.Mail.Send(ctx, mail.Message{
		To: email, Subject: "Confirm your email", Tag: "Welcome", Button: "Confirm my email", Link: w.WebURL + "/confirm#code=" + code,
		Text: "One step left. Confirm your email address and enter the password you chose, and your account opens.",
		Note: "The link works for 24 hours. If you did not sign up for CosmicForge Pay, ignore this email: no account will be created.",
		Key:  "sign-up-" + j.Args.ID + "-" + code[:8],
	}))
}

// StepCode emails the code of a second step.
type StepCode struct {
	ID string `json:"id"`
}

func (StepCode) Kind() string { return "step_code_v1" }
func (StepCode) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue, Priority: 1}
}

type StepCodeWorker struct {
	river.WorkerDefaults[StepCode]
	Pool  *pgxpool.Pool
	Mail  Mailer
	Steps secondstep.Key
}

func (w *StepCodeWorker) Work(ctx context.Context, j *river.Job[StepCode]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid challenge"))
	}
	var email *string
	if e := w.Pool.QueryRow(ctx, "select cufs.challenge_mail($1)", j.Args.ID).Scan(&email); e != nil || email == nil {
		return e // without an email: already used or too old, so the code would not help
	}
	return outcome(j.JobRow, w.Mail.Send(ctx, mail.Message{
		To: *email, Subject: "Your security code", Tag: "Security", Code: w.Steps.EmailCode(j.Args.ID),
		Text: "Type this code on the CosmicForge Pay page that asked for it. It works for 10 minutes.",
		Note: "If you did not just sign in or confirm something, someone else knows your password. Choose a new one now with \"Forgot password?\" on the sign-in page, and give this code to nobody.",
		Key:  "step-" + j.Args.ID + "-" + strconv.FormatInt(j.ID, 10),
	}))
}

// Invitation emails a person who is invited to a shop.
type Invitation struct {
	ID string `json:"id"`
}

func (Invitation) Kind() string { return "invitation_v1" }
func (Invitation) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

type InvitationWorker struct {
	river.WorkerDefaults[Invitation]
	Pool   *pgxpool.Pool
	Mail   Mailer
	WebURL string
}

// looksLikeLink finds names that a mail app would turn into a link.
var looksLikeLink = regexp.MustCompile(`(?i)[:/@]|www|[^\s.]\.[^\s.]`)

func (w *InvitationWorker) Work(ctx context.Context, j *river.Job[Invitation]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid invitation"))
	}
	var email, shop, role, by string
	e := w.Pool.QueryRow(ctx, "select email,shop,role,invited_by from cufs.invitation_notice($1)", j.Args.ID).Scan(&email, &shop, &role, &by)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // cancelled, replaced, too old, or a disabled account
	}
	if e != nil {
		return e
	}
	facts := [][2]string{{"Your role", role}, {"Invited by", by}}
	// Anyone can name a shop anything, and this email goes to people who never heard of us.
	if !looksLikeLink.MatchString(shop) {
		facts = append([][2]string{{"Shop", shop}}, facts...)
	}
	// The code exists only in this function and in the email. Earlier ones keep working, in case they did arrive.
	code := store.NewSecret()
	var allowed bool
	if e = w.Pool.QueryRow(ctx, "select cufs.email_invitation_code($1,$2)", j.Args.ID, store.Digest(code)).Scan(&allowed); e != nil || !allowed {
		return e
	}
	return outcome(j.JobRow, w.Mail.Send(ctx, mail.Message{
		To: email, Subject: "You are invited to a shop", Tag: "Invitation", Button: "See the invitation", Link: w.WebURL + "/join#code=" + code,
		Text: "You are invited to work in a shop on CosmicForge Pay, where businesses take payments.", Facts: facts,
		Note: "The link works for 7 days. If you do not know this person, ignore this email: nothing will happen.",
		Key:  "invitation-" + j.Args.ID + "-" + code[:8],
	}))
}

// TeamEvent tells people that the team of a shop changed.
type TeamEvent struct {
	ID string `json:"id"`
}

func (TeamEvent) Kind() string { return "team_event_v1" }
func (TeamEvent) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

type TeamWorker struct {
	river.WorkerDefaults[TeamEvent]
	Pool  *pgxpool.Pool
	Queue *river.Client[pgx.Tx]
}

func (w *TeamWorker) Work(ctx context.Context, j *river.Job[TeamEvent]) error {
	if !financial.ValidID(j.Args.ID) {
		return river.JobCancel(telemetry.SafeError("invalid event"))
	}
	return pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		return sendAll(ctx, tx, w.Queue, "select notification::text from cufs.notify_team($1) where send", j.Args.ID)
	})
}

// outcome turns a sending error into what River must do: wait, stop or try again.
func outcome(j *rivertype.JobRow, e error) error {
	switch {
	case errors.Is(e, mail.ErrRefused):
		return river.JobCancel(e)
	case errors.Is(e, mail.ErrBusy) && time.Since(j.CreatedAt) < patience:
		return river.JobSnooze(time.Minute + time.Duration(j.ID%30)*time.Second) // spread out; does not use up a try
	}
	return e
}

// details are the parts of a notification that only its email shows.
type details struct {
	Intro  string      `json:"intro"`
	Tag    string      `json:"tag"`
	Tone   string      `json:"tone"`
	Amount string      `json:"amount"`
	Button string      `json:"button"`
	Facts  [][2]string `json:"facts"`
}

type EmailWorker struct {
	river.WorkerDefaults[Email]
	Pool   *pgxpool.Pool
	Mail   Mailer
	WebURL string
}

func (w *EmailWorker) Work(ctx context.Context, j *river.Job[Email]) error {
	id := j.Args.NotificationID
	if !financial.ValidID(id) {
		return river.JobCancel(telemetry.SafeError("invalid notification"))
	}
	m := mail.Message{Key: "notification-" + id, Button: "Open CosmicForge Pay", Settings: w.WebURL + "/notifications"}
	var security bool
	var d details
	e := w.Pool.QueryRow(ctx, "select email,title,body,link,security,details from cufs.notification_mail($1)", id).Scan(&m.To, &m.Subject, &m.Text, &m.Link, &security, &d)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // already sent, or the person may no longer see it
	}
	if e != nil {
		return e
	}
	m.Link = w.WebURL + m.Link
	m.Amount, m.Facts, m.Tag, m.Tone = d.Amount, d.Facts, d.Tag, d.Tone
	if d.Intro != "" {
		m.Text = d.Intro
	}
	if d.Button != "" {
		m.Button = d.Button
	}
	if security && d.Button == "" {
		m.Button, m.Settings = "This was not me", ""
		m.Note = "If this was you, there is nothing to do. If not, use the button to choose a new password now."
	}
	sent := w.Mail.Send(ctx, m)
	result := outcome(j.JobRow, sent)
	var later *river.JobSnoozeError
	if sent != nil && (errors.As(result, &later) || (j.Attempt < j.MaxAttempts && !errors.Is(sent, mail.ErrRefused))) {
		return result
	}
	if _, e = w.Pool.Exec(ctx, "select cufs.finish_mail($1,$2)", id, sent == nil); e != nil {
		return e // sent again later with the same key, which the provider recognises
	}
	return result
}

const forgetAtOnce = 200

type CleanUpWorker struct {
	river.WorkerDefaults[CleanUp]
	Pool *pgxpool.Pool
}

func (w *CleanUpWorker) Work(ctx context.Context, _ *river.Job[CleanUp]) error {
	if _, e := w.Pool.Exec(ctx, "select cufs.clean_up()"); e != nil {
		return e
	}
	// Details that a retention rule no longer keeps, a few at a time so that no shop waits for long.
	for {
		var n int
		if e := w.Pool.QueryRow(ctx, "select cufs.forget_old($1)", forgetAtOnce).Scan(&n); e != nil || n < forgetAtOnce {
			return e
		}
	}
}

// failures logs what went wrong without the job's content or raw error text.
type failures struct{ log *slog.Logger }

func (f failures) HandleError(_ context.Context, j *rivertype.JobRow, e error) *river.ErrorHandlerResult {
	f.log.Error("job failed", "kind", j.Kind, "job", j.ID, "attempt", j.Attempt, "last", j.Attempt >= j.MaxAttempts, "reason", telemetry.Describe(e))
	return nil
}
func (f failures) HandlePanic(_ context.Context, j *rivertype.JobRow, _ any, trace string) *river.ErrorHandlerResult {
	f.log.Error("job panic", "kind", j.Kind, "job", j.ID, "attempt", j.Attempt, "stack", trace)
	return nil
}
