// Operator command: creates merchants and controls who can sign in to them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/config"
	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

const usage = `Usage:
  merchant invite  -email <email>      creates an account, or lets it choose a new password
  merchant disable -email <email>      signs the account out and blocks it
  merchant reset-second-step -email <email>  for a lost phone and lost backup codes: codes come by email again
  merchant create -name "Shop name" -owner <email>
  merchant set    -merchant <merchant ID> -user <email> -role <role>
  merchant remove -merchant <merchant ID> -user <email>
  merchant maximum -merchant <merchant ID, or all> -kind <refund or transfer> -payment <kobo> -day <kobo> -month <kobo> -reason <text>
  merchant risk    -merchant <merchant ID, or all> -kind <payment, refund, transfer or settlement> -stop <kobo> -review <kobo> -count <number> -wait <hours> -reason <text>
  merchant signal-rules
  merchant signal-rule -kind <kind of fraud signal> -state <any, strong or off> -count <days> -reason <text>
  merchant cases
  merchant decide  -merchant <merchant ID> -request <request ID> -decision <allow or stop> -by <your name> -reason <text>
  merchant list
  merchant app        -merchant <merchant ID> -application <application ID> -code <short name> -name <name people see> -scopes <scopes> -redirects <addresses, or none> -event-key <key, or none>
  merchant app-secret -code <short name>
  merchant app-stop   -code <short name>
  merchant apps
  merchant staff      -email <email> -name <name> -role <role> -reason <text>
  merchant staff-stop -email <email> -reason <text>
  merchant providers
  merchant provider-messages
  merchant provider-message-retry -message <message ID> -reason <text>
  merchant events         -merchant <merchant ID> -request <ID of a payment, payout, plan, batch, settlement, dispute or checkout>
  merchant events-waiting
  merchant event-replay   -merchant <merchant ID> -request <the same ID> -reason <text>
  merchant retention
  merchant retention-set -kind <checkout_details or closed_accounts> -count <days, or none> -reason <text>
  merchant keys
  merchant key-leaked -key <name of the key> -reason <text>
  merchant key-retire -key <name of the key> -reason <text>
  merchant provider   -code <provider> -state <active, draining or stopped> -rank <number, or 0 to keep it> -reason <text>

A maximum is the most that may leave a shop, whatever limits it sets itself. Write none for no maximum of that sort.
What is set for one shop replaces, for that shop, what is set for all.

A risk rule works the same way. Above -stop nothing runs. Above -review, or after -count requests in 24 hours, each one waits
until a person decides it here; cases lists them. -wait is how long a new recipient, or a changed settlement account, waits.
A payment can only be stopped, and a settlement can only wait: write none for the rest.

A signal rule says when a warning of an app makes requests wait for a person, in every app and shop: any warning; only a strong one,
where the app is sure or two apps warn about the same person; or off. -count is how many days a new warning lasts.

events shows what happened to one record, in order, and when each event was handled; events-waiting lists what was not handled for ten minutes in any shop.
event-replay handles the events of a record again. What was done already is not done twice, and it moves no money that nobody approved.
provider-message-retry looks again at a message of a provider that was set aside. It is still not believed: the provider is asked.

An app is one of CosmicForge's own, such as HealthNet. Never add one for anybody else: people trust what it shows them.
Scopes, with commas between: read, payments, people, events, sign_in, signals. -redirects are the https addresses a person returns to after sign-in,
with commas between. -event-key is the app's public Ed25519 key in base64; the private one stays with the app.
app-secret shows a new secret once; the one before it works for one more day. app-stop ends everything the app can do, at once.

staff is for people who work at CosmicForge, with an email that no shop uses. Make the first security_admin here; they add everybody else.
Staff roles: compliance, treasury_maker, treasury_checker, support, auditor, security_admin.

providers lists who carries out payments and payouts, how they are doing and what is with them. The lowest rank is asked first.
draining gives a provider nothing new: it finishes what it has, and refunds of its payments still go to it. stopped works only when nothing depends on it.
provider-messages lists the last 100 messages that providers sent, and what became of each.

retention shows how long customers' details at checkout are kept: their email, phone and order. With retention-set, details of closed checkouts that are
older are erased every day and cannot come back; money records stay, and so does what is under a legal hold.
closed_accounts is whose account a closed one was, for people who were in a shop. Set either only once the owner and a lawyer decided.

keys lists the main keys by name, never the keys themselves, and what still depends on each. key-retire ends one that was replaced; it refuses while
something needs it. key-leaked is for one that somebody else may have. Follow docs/KEYS.md for both.

Give the code from invite to that person only. It works once, for 24 hours.
Before reset-second-step, make sure who is asking: speak to the person, do not trust an email.
Roles: `

func main() {
	if e := run(os.Args[1:], os.Stdout); e != nil {
		fmt.Fprintln(os.Stderr, "Error:", e)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	help := errors.New("\n" + usage + strings.Join(store.Roles, ", "))
	if len(args) == 0 {
		return help
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	name, owner, email := f.String("name", "", ""), f.String("owner", "", ""), f.String("email", "", "")
	merchant, user, role := f.String("merchant", "", ""), f.String("user", "", ""), f.String("role", "", "")
	kind, payment, day, month, reason := f.String("kind", "", ""), f.String("payment", "", ""), f.String("day", "", ""), f.String("month", "", ""), f.String("reason", "", "")
	stop, review, count, wait := f.String("stop", "", ""), f.String("review", "", ""), f.String("count", "", ""), f.String("wait", "", "")
	request, decision, by := f.String("request", "", ""), f.String("decision", "", ""), f.String("by", "", "")
	code, application, scopes := f.String("code", "", ""), f.String("application", "", ""), f.String("scopes", "", "")
	redirects, eventKey := f.String("redirects", "", ""), f.String("event-key", "", "")
	state, rank := f.String("state", "", ""), f.Int("rank", 0, "")
	mainKey, message := f.String("key", "", ""), f.String("message", "", "")
	if f.Parse(args[1:]) != nil || f.NArg() > 0 {
		return help
	}
	given := []string{}
	f.Visit(func(x *flag.Flag) { given = append(given, x.Name) })
	// Visit returns the options in alphabetical order.
	want, known := map[string]string{"create": "name owner", "set": "merchant role user", "remove": "merchant user", "list": "", "maximum": "day kind merchant month payment reason", "risk": "count kind merchant reason review stop wait", "signal-rules": "", "signal-rule": "count kind reason state", "cases": "", "app": "application code event-key merchant name redirects scopes", "app-secret": "code", "app-stop": "code", "apps": "", "staff": "email name reason role", "staff-stop": "email reason", "providers": "", "provider-messages": "", "provider-message-retry": "message reason", "events": "merchant request", "events-waiting": "", "event-replay": "merchant reason request", "retention": "", "keys": "", "key-retire": "key reason", "key-leaked": "key reason", "retention-set": "count kind reason", "provider": "code rank reason state", "decide": "by decision merchant reason request", "invite": "email", "disable": "email", "reset-second-step": "email"}[args[0]]
	if !known || strings.Join(given, " ") != want {
		return help
	}
	maximum, rule := financial.Maximum{Kind: *kind}, financial.RiskRule{Kind: *kind}
	if numbers := map[string]map[*string]**int64{
		"maximum": {payment: &maximum.PerPayment, day: &maximum.PerDay, month: &maximum.PerMonth},
		"risk":    {stop: &rule.StopOver, review: &rule.ReviewOver, count: &rule.ReviewCount, wait: &rule.WaitHours},
	}[args[0]]; numbers != nil {
		for text, to := range numbers {
			if *text == "none" {
				continue
			}
			n, e := strconv.ParseInt(*text, 10, 64)
			if e != nil {
				return errors.New("write whole numbers in digits only (amounts in kobo), or none")
			}
			*to = &n
		}
	}

	c, e := config.LoadRuntime("merchant")
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p, e := store.Connect(ctx, c)
	if e != nil {
		return e
	}
	defer p.Close()
	if e = store.CheckRuntime(ctx, p, "cufs_migrator", c.Environment); e != nil {
		return e
	}
	m := store.Merchants{Pool: p}
	var result any
	switch args[0] {
	case "create":
		result, e = m.Create(ctx, *name, *owner)
	case "set":
		e = m.SetMember(ctx, *merchant, *user, *role)
		result = map[string]string{"merchant_id": *merchant, "user": *user, "role": *role}
	case "remove":
		e = m.RemoveMember(ctx, *merchant, *user)
		result = map[string]string{"merchant_id": *merchant, "removed": *user}
	case "invite":
		result, e = store.Invite(ctx, p, *email)
	case "disable":
		e = store.Disable(ctx, p, *email)
		result = map[string]string{"disabled": *email}
	case "reset-second-step":
		e = store.ResetSecondStep(ctx, p, *email)
		result = map[string]string{"reset": *email}
	case "maximum":
		e = m.SetMaximum(ctx, *merchant, maximum, *reason)
		result = map[string]any{"merchant_id": *merchant, "maximum": maximum}
	case "risk":
		e = m.SetRiskRule(ctx, *merchant, rule, *reason)
		result = map[string]any{"merchant_id": *merchant, "rule": rule}
	case "signal-rules":
		result, e = m.SignalRules(ctx)
	case "signal-rule":
		days, x := strconv.Atoi(*count)
		if x != nil {
			return errors.New("write the days in digits only")
		}
		set := financial.SignalRule{Kind: *kind, ActsOn: *state, Days: days}
		e = m.SetSignalRule(ctx, set, *reason)
		result = map[string]any{"rule": set}
	case "cases":
		result, e = m.RiskCases(ctx)
	case "decide":
		e = m.DecideRisk(ctx, *merchant, *request, *decision, *by, *reason)
		result = map[string]string{"merchant_id": *merchant, "request_id": *request, "decision": *decision}
	case "app":
		app := store.ConnectedApp{Code: *code, Name: *name, Merchant: *merchant, Application: *application, Scopes: listed(*scopes), Redirects: listed(*redirects)}
		if *eventKey != "none" {
			app.EventKey = *eventKey
		}
		e = m.SetApp(ctx, app)
		result = map[string]any{"app": *code, "merchant_id": *merchant, "scopes": app.Scopes, "redirect_uris": app.Redirects}
	case "app-secret":
		var secret string
		secret, e = m.AppSecret(ctx, *code)
		result = map[string]string{"app": *code, "secret": secret}
	case "app-stop":
		e = m.StopApp(ctx, *code)
		result = map[string]string{"stopped": *code}
	case "staff":
		result, e = m.PutStaff(ctx, store.NewStaff{Email: *email, Name: *name, Role: *role, Reason: *reason})
	case "providers":
		result, e = m.Providers(ctx)
	case "provider-messages":
		result, e = m.ProviderMessages(ctx)
	case "provider-message-retry", "event-replay":
		client, x := jobs.Inserter(p)
		if x != nil {
			return x
		}
		queue := jobs.Publisher{Client: client}
		if args[0] == "event-replay" {
			var n int
			n, e = m.Replay(ctx, queue, *merchant, *request, *reason)
			result = map[string]any{"merchant_id": *merchant, "record_id": *request, "events": n}
		} else {
			e = m.RetryMessage(ctx, queue, *message, *reason)
			result = map[string]string{"message": *message, "state": "received"}
		}
	case "events":
		result, e = m.Events(ctx, *merchant, *request)
	case "events-waiting":
		result, e = m.Unhandled(ctx)
	case "provider":
		e = m.SetProvider(ctx, *code, *state, *rank, *reason)
		result = map[string]any{"provider": *code, "state": *state}
	case "keys":
		result, e = m.MainKeys(ctx)
	case "key-retire", "key-leaked":
		e = m.EndMainKey(ctx, *mainKey, *reason, args[0] == "key-leaked")
		result = map[string]any{"key": *mainKey, "done": args[0]}
	case "retention":
		result, e = m.Retention(ctx)
	case "retention-set":
		var days *int
		if *count != "none" {
			n, x := strconv.Atoi(*count)
			if x != nil {
				return errors.New("write the days in digits only, or none")
			}
			days = &n
		}
		e = m.SetRetention(ctx, *kind, days, *reason)
		result = map[string]any{"what": *kind, "days": days}
	case "staff-stop":
		e = m.StopStaff(ctx, *email, *reason)
		result = map[string]string{"stopped": *email}
	case "apps":
		result, e = m.Apps(ctx)
	case "list":
		result, e = m.List(ctx)
	}
	if e != nil {
		return e
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(result)
}

// listed reads values with commas between them; none is an empty list.
func listed(s string) []string {
	out := []string{}
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" && s != "none" {
			out = append(out, v)
		}
	}
	return out
}
