// Package mail sends email through Resend, or into a pretend inbox on a developer's computer.
package mail

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	netmail "net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
)

const resendURL = "https://api.resend.com"

var (
	// ErrBusy means the provider wants us to slow down or our quota is used up. Trying later will work.
	ErrBusy = telemetry.SafeError("email provider limit reached")
	// ErrRefused means this message will never be accepted, such as an address that cannot exist.
	ErrRefused = telemetry.SafeError("email refused by provider")
)

type Message struct {
	To, Subject, Text, Link, Button string
	// Code is shown very large, for typing. Such an email needs no Link or Button.
	Code string
	// Amount is shown large; Facts are pairs of label and value below it.
	Amount string
	Facts  [][2]string
	// Tag is a short label; Tone colours it: "waiting", "good", "bad" or empty.
	Tag, Tone string
	// Note is a small text under the button. Settings is the link for choosing emails.
	Note, Settings string
	// Key makes a repeated send harmless: the provider delivers one key once within 24 hours.
	Key string
}
type Sender struct {
	From, APIKey string
	// LocalURL is the pretend inbox. When it is set, nothing ever leaves this computer.
	LocalURL string
	// Label marks the subject outside production, such as "staging".
	Label string
	HTTP  *http.Client
	base  string
}

func New(from, key, local, environment string) (Sender, error) {
	if _, e := netmail.ParseAddress(from); e != nil {
		return Sender{}, errors.New("EMAIL_FROM must look like: CosmicForge Pay <pay@example.com>")
	}
	s := Sender{From: from, APIKey: key, LocalURL: local, base: resendURL, HTTP: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if environment != "production" {
		s.Label = environment
	}
	return s, nil
}

//go:embed email.html
var source string

// colours mark what kind of message it is: the line at the top and the label.
type colours struct{ Strong, Pale string }

var tones = map[string]colours{
	"":        {"#4254b9", "#e9ecfb"},
	"waiting": {"#8f5d00", "#fdf1d7"},
	"good":    {"#1f7a50", "#e0f5ea"},
	"bad":     {"#b3364a", "#fce6ea"},
}

// The template escapes names and references, so a merchant cannot put its own markup in our emails.
// It also removes comments, so the ones that Outlook for Windows understands are added as functions.
var page = template.Must(template.New("mail").Funcs(template.FuncMap{
	"notOutlook":    func() template.HTML { return "<!--[if !mso]><!-->" },
	"endNotOutlook": func() template.HTML { return "<!--<![endif]-->" },
}).Parse(source))

func (m Message) plain() string {
	lines := []string{m.Text}
	if m.Code != "" {
		lines = append(lines, "", m.Code)
	}
	if m.Amount != "" {
		lines = append(lines, "", "Amount: "+m.Amount)
	} else if len(m.Facts) > 0 {
		lines = append(lines, "")
	}
	for _, f := range m.Facts {
		lines = append(lines, f[0]+": "+f[1])
	}
	if m.Link != "" {
		lines = append(lines, "", m.Button+": "+m.Link)
	}
	if m.Note != "" {
		lines = append(lines, "", m.Note)
	}
	lines = append(lines, "", "We never ask for your password or a code by email or phone.")
	if m.Settings != "" {
		lines = append(lines, "Choose which emails you get: "+m.Settings)
	}
	return strings.Join(lines, "\n") + "\n"
}

// Send delivers one message. Errors never contain the address or the content.
func (s Sender) Send(ctx context.Context, m Message) (e error) {
	var html bytes.Buffer
	data := struct {
		Message
		Label  string
		Colour colours
	}{m, s.Label, tones[m.Tone]}
	if e = page.Execute(&html, data); e != nil {
		return telemetry.SafeError("email template failed")
	}
	subject := m.Subject
	if s.Label != "" {
		subject = "[" + s.Label + "] " + subject
	}
	text := m.plain()
	url, body := s.base+"/emails", map[string]any{"from": s.From, "to": []string{m.To}, "subject": subject, "html": html.String(), "text": text}
	if s.LocalURL != "" {
		from, _ := netmail.ParseAddress(s.From)
		url, body = s.LocalURL+"/api/v1/send", map[string]any{"From": map[string]string{"Email": from.Address, "Name": from.Name}, "To": []map[string]string{{"Email": m.To}}, "Subject": subject, "HTML": html.String(), "Text": text}
	}
	payload, _ := json.Marshal(body)
	r, e := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if e != nil {
		return telemetry.SafeError("email request invalid")
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", "cosmicforge-pay")
	if s.LocalURL == "" {
		r.Header.Set("Authorization", "Bearer "+s.APIKey)
		if m.Key != "" {
			r.Header.Set("Idempotency-Key", m.Key)
		}
	}
	res, e := s.HTTP.Do(r)
	if e != nil {
		return telemetry.SafeError("email provider unreachable: " + telemetry.Describe(e))
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return nil
	case res.StatusCode == http.StatusTooManyRequests:
		return ErrBusy
	case res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnprocessableEntity:
		return ErrRefused
	}
	// A wrong key (401, 403) is retried as well: someone can correct it while the email waits.
	return telemetry.SafeError("email provider returned status " + strconv.Itoa(res.StatusCode))
}
