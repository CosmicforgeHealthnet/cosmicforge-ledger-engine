package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
)

// Receipt emails the customer of a paid checkout session. It carries only the IDs.
type Receipt struct {
	TenantID  string `json:"tenant_id"`
	SessionID string `json:"session_id"`
}

func (Receipt) Kind() string { return "checkout_receipt_v1" }
func (Receipt) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 8, Queue: emailQueue}
}

type ReceiptWorker struct {
	river.WorkerDefaults[Receipt]
	Pool *pgxpool.Pool
	Mail Mailer
}

// naira shows an amount in minor units, such as ₦2,500.00.
func naira(minor int64) string {
	whole, out := fmt.Sprint(minor/100), ""
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			out += ","
		}
		out += string(r)
	}
	return fmt.Sprintf("₦%s.%02d", out, minor%100)
}

func (w *ReceiptWorker) Work(ctx context.Context, j *river.Job[Receipt]) error {
	if !financial.ValidID(j.Args.TenantID) || !financial.ValidID(j.Args.SessionID) {
		return river.JobCancel(telemetry.SafeError("invalid receipt"))
	}
	var email, shop, reference, method string
	var last4 *string
	var amount int64
	var paid time.Time
	e := w.Pool.QueryRow(ctx, "select email,shop,amount_minor,reference,method,card_last4,paid_at from cufs.receipt_mail($1,$2)", j.Args.TenantID, j.Args.SessionID).
		Scan(&email, &shop, &amount, &reference, &method, &last4, &paid)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil // already sent, or nothing to send
	}
	if e != nil {
		return e
	}
	with := "Bank transfer"
	if method == "card" && last4 != nil {
		with = "Card ···· " + *last4
	}
	// This goes to people who may never have heard of us, and anyone can name a shop anything.
	shown := shop
	if looksLikeLink.MatchString(shop) {
		shown = "the shop"
	}
	m := mail.Message{
		To: email, Subject: "Your payment receipt", Tag: "Paid", Tone: "good", Amount: naira(amount),
		Text: "Thank you. Your payment to " + shown + " went through. Keep this email as your receipt.",
		Facts: [][2]string{{"Paid to", shown}, {"Reference", reference}, {"Paid with", with},
			{"Date", paid.In(time.FixedZone("WAT", 3600)).Format("2 Jan 2006, 15:04") + " (Lagos)"}},
		Note: "This was a test payment in the CosmicForge Pay sandbox, so no real money moved. Questions about your order go to the shop.",
		Key:  "receipt-" + j.Args.SessionID,
	}
	sent := w.Mail.Send(ctx, m)
	result := outcome(j.JobRow, sent)
	var later *river.JobSnoozeError
	if sent != nil && (errors.As(result, &later) || (j.Attempt < j.MaxAttempts && !errors.Is(sent, mail.ErrRefused))) {
		return result
	}
	if _, e = w.Pool.Exec(ctx, "select cufs.finish_receipt($1,$2,$3)", j.Args.TenantID, j.Args.SessionID, sent == nil); e != nil {
		return e
	}
	return result
}
