package jobs_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/mail"
	"github.com/cosmicforge-fintech/cufs/internal/secondstep"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

const web = "https://pay.example.test"

// outbox stands in for the email provider. fail says how many sends to one address fail first.
type outbox struct {
	sync.Mutex
	sent map[string][]mail.Message
	fail map[string]int
}

func (o *outbox) Send(_ context.Context, m mail.Message) error {
	o.Lock()
	defer o.Unlock()
	if o.fail[m.To] > 0 {
		o.fail[m.To]--
		return telemetry.SafeError("provider down")
	}
	o.sent[m.To] = append(o.sent[m.To], m)
	return nil
}

// to returns the messages to one person, except those with a code for the second step.
func (o *outbox) to(email string) []mail.Message {
	o.Lock()
	defer o.Unlock()
	return slices.DeleteFunc(slices.Clone(o.sent[email]), func(m mail.Message) bool { return m.Code != "" })
}
func (o *outbox) codes(email string) []mail.Message {
	o.Lock()
	defer o.Unlock()
	return slices.DeleteFunc(slices.Clone(o.sent[email]), func(m mail.Message) bool { return m.Code == "" })
}

type world struct {
	t             *testing.T
	ctx           context.Context
	admin, worker *pgxpool.Pool
	accounts      store.Accounts
	finance       store.Financial
	mail          *outbox
	log           *bytes.Buffer
	shop          string
	looked        time.Time
	// before is the newest job that was there when the test began.
	before int64
}
type person struct{ id, email string }

func newWorld(t *testing.T) *world {
	t.Helper()
	api := testdb.API(t)
	w := &world{t: t, ctx: context.Background(), admin: testdb.Migrator(t), worker: testdb.Worker(t), accounts: testdb.Accounts(t, api),
		finance: testdb.Financial(t, api), mail: &outbox{sent: map[string][]mail.Message{}, fail: map[string]int{}}, log: &bytes.Buffer{}}
	if e := w.admin.QueryRow(w.ctx, "insert into cufs.tenants(name) values('Ada <b>Stores</b>') returning id::text").Scan(&w.shop); e != nil {
		t.Fatal(e)
	}
	if e := w.admin.QueryRow(w.ctx, "select coalesce(max(id),0) from river_job").Scan(&w.before); e != nil {
		t.Fatal(e)
	}
	return w
}

// run starts the real worker process' queue.
func (w *world) run() {
	w.t.Helper()
	// Packages are tested one after another, and the API tests leave hundreds of jobs that nothing worked on, emails among
	// them. They are not this test's, and waiting behind them could take longer than any wait here.
	w.exec("delete from river_job where state in ('available','scheduled','retryable') and id<=$1", w.before)
	q, e := jobs.Runner(w.worker, jobs.Options{Workers: 4, Mail: w.mail, WebURL: web, Steps: testdb.Steps(), Log: slog.New(slog.NewTextHandler(w.log, nil))})
	if e == nil {
		e = q.Start(w.ctx)
	}
	if e != nil {
		w.t.Fatal(e)
	}
	w.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if e := q.Stop(ctx); e != nil {
			w.t.Error(e)
		}
	})
}
func (w *world) exec(q string, args ...any) {
	w.t.Helper()
	if _, e := w.admin.Exec(w.ctx, q, args...); e != nil {
		w.t.Fatal(e)
	}
}

// member makes an account; a role also puts it in the shop.
func (w *world) member(role string) person {
	w.t.Helper()
	p := person{email: strings.ToLower(testdb.Key()) + "@example.test"}
	if e := w.admin.QueryRow(w.ctx, "insert into cufs.accounts(email) values($1) returning id::text", p.email).Scan(&p.id); e != nil {
		w.t.Fatal(e)
	}
	if role != "" {
		w.exec("insert into cufs.memberships(tenant_id,issuer,subject,role) values($1,$2,$3,$4)", w.shop, store.AccountIssuer, p.id, role)
	}
	return p
}
func (w *world) as(p person, role string) identity.Principal {
	return identity.Principal{Issuer: store.AccountIssuer, Subject: p.id, Role: role, TenantID: w.shop}
}
func (w *world) create(p person, role, kind string) financial.Intent {
	w.t.Helper()
	in := financial.CreateIntent{Kind: kind, AmountMinor: 125050, Currency: "NGN", Reference: testdb.Key()}
	if kind == "refund" {
		in.PaymentID = w.create(p, role, "payment").ID
		w.confirm(in.PaymentID)
	}
	if kind == "transfer" {
		testdb.Fund(w.t, w.admin, w.shop, 2*in.AmountMinor)
	}
	x, _, e := w.finance.Create(w.ctx, w.as(p, role), in, testdb.Key())
	if e != nil {
		w.t.Fatal(e)
	}
	return x
}
func (w *world) confirm(id string) {
	w.t.Helper()
	if _, e := w.finance.ConfirmSandbox(w.ctx, w.as(person{id: "operator"}, "sandbox_operator"), id); e != nil {
		w.t.Fatal(e)
	}
}
func (w *world) decide(p person, id, decision string) {
	w.t.Helper()
	if _, e := w.finance.Decide(w.ctx, w.as(p, "checker"), id, decision, "checked"); e != nil {
		w.t.Fatal(e)
	}
}
func (w *world) list(p person) []store.Notification {
	w.t.Helper()
	out, _, e := w.accounts.Notifications(w.ctx, p.id, 50, 0)
	if e != nil {
		w.t.Fatal(e)
	}
	return out
}

// signIn does both steps, with the code from the email, and returns the session.
func (w *world) signIn(p person, pass, device string) (string, error) {
	w.t.Helper()
	before := len(w.mail.codes(p.email))
	_, token, step, e := w.accounts.SignIn(w.ctx, p.email, pass, device, "Chrome on Windows")
	if e != nil || step == nil {
		return token, e
	}
	w.wait("the code", func() bool { return len(w.mail.codes(p.email)) == before+1 })
	m := w.mail.codes(p.email)[before]
	if token != "" || m.Link != "" || strings.Contains(m.Subject+m.Text+m.Note, m.Code) {
		w.t.Fatalf("%+v", m)
	}
	g, e := w.accounts.Try(w.ctx, step.Token)
	if e != nil {
		return "", e
	}
	token = store.NewSecret()
	_, e = w.accounts.Finish(w.ctx, g, m.Code, token, store.Device{Value: device, Browser: "Chrome on Windows"})
	return token, e
}

// topic returns the notifications of one kind, newest first.
func (w *world) topic(p person, topic string) (out []store.Notification) {
	w.t.Helper()
	for _, n := range w.list(p) {
		if n.Topic == topic {
			out = append(out, n)
		}
	}
	return out
}
func (w *world) wait(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("never happened: %s\n%s", what, w.log)
		}
	}
}

// settled waits until every job about this shop has been worked on, so that an absent message is really absent.
func (w *world) settled() {
	w.t.Helper()
	w.wait("all jobs done", func() bool {
		var open int
		if e := w.admin.QueryRow(w.ctx, `select count(*) from river_job where state in ('available','running','retryable','scheduled') and (args->'event'->>'tenant_id'=$1
 or args->>'notification_id' in (select id::text from cufs.notifications where tenant_id=$1::uuid))`, w.shop).Scan(&open); e != nil {
			w.t.Fatal(e)
		}
		return open == 0
	})
}
func (w *world) emailState(p person, topic string) (out string) {
	w.t.Helper()
	if e := w.admin.QueryRow(w.ctx, "select coalesce(string_agg(email_state,',' order by created_at),'') from cufs.notifications where account_id=$1 and topic=$2", p.id, topic).Scan(&out); e != nil {
		w.t.Fatal(e)
	}
	return out
}

func TestTheRightPeopleAreTold(t *testing.T) {
	w := newWorld(t)
	owner, maker, checker, auditor := w.member("owner"), w.member("maker"), w.member("checker"), w.member("auditor")
	stranger := w.member("") // has an account, but not in this shop
	gone := w.member("checker")
	w.exec("update cufs.memberships set active=false where subject=$1", gone.id)
	disabled := w.member("checker")
	w.exec("update cufs.accounts set active=false where id=$1", disabled.id)
	w.run()

	refund := w.create(maker, "maker", "refund")
	w.settled()
	asked := w.topic(checker, "approvals")
	if len(asked) != 1 || asked[0].Title != "A refund needs your approval" || asked[0].MerchantID != w.shop || asked[0].Read ||
		asked[0].Link != "/refunds?record="+refund.ID+"&shop="+w.shop || asked[0].Body != "Refund "+refund.Reference+" for ₦1,250.50 at Ada <b>Stores</b> is waiting for you to approve or reject it." {
		t.Fatalf("%+v", asked)
	}
	if m := w.mail.to(checker.email); len(m) != 1 || m[0].Subject != asked[0].Title || m[0].Link != web+asked[0].Link || m[0].Key != "notification-"+asked[0].ID {
		t.Fatalf("%+v", m)
	}
	if m := w.mail.to(checker.email)[0]; m.Amount != "₦1,250.50" || m.Tone != "waiting" || m.Button != "Review refund" || m.Settings != web+"/notifications" ||
		len(m.Facts) != 4 || m.Facts[1] != [2]string{"Reference", refund.Reference} || m.Facts[2] != [2]string{"Shop", "Ada <b>Stores</b>"} {
		t.Fatalf("%+v", m)
	}
	if n := w.topic(owner, "approvals"); len(n) != 1 || len(w.mail.to(owner.email)) != 1 {
		t.Fatalf("an owner can approve, so they are asked too: %+v", n)
	}
	// The refund's payment was confirmed first: the owner and its maker see that, without an email.
	for _, p := range []person{owner, maker} {
		if n := w.topic(p, "payments"); len(n) != 1 || w.emailState(p, "payments") != "off" {
			t.Fatalf("%+v", n)
		}
	}

	w.decide(checker, refund.ID, "approved")
	transfer := w.create(maker, "maker", "transfer")
	w.settled()
	w.decide(checker, transfer.ID, "rejected")
	w.settled()
	told := w.topic(maker, "decisions")
	if len(told) != 2 || told[0].Title != "Your transfer was rejected" || told[1].Title != "Your refund was approved" || !strings.HasPrefix(told[0].Link, "/transfers?record="+transfer.ID) {
		t.Fatalf("%+v", told)
	}
	if m := w.mail.to(maker.email); len(m) != 2 || m[0].Tone != "good" || m[1].Tone != "bad" {
		t.Fatalf("%+v", m)
	}
	if n := w.list(checker); len(n) != 2 {
		t.Fatalf("the checker must not be told about their own decisions: %+v", n)
	}
	if n := w.list(owner); len(n) != 3 || len(w.mail.to(owner.email)) != 2 { // two to approve, one payment
		t.Fatalf("%+v", n)
	}
	for _, p := range []person{auditor, stranger, gone, disabled} {
		if n := w.list(p); len(n) != 0 || len(w.mail.to(p.email)) != 0 {
			t.Fatalf("%+v", n)
		}
	}
	if strings.Contains(w.log.String(), "job failed") {
		t.Fatal(w.log)
	}
}

func TestAnOwnerWhoDecidesAloneIsNotToldAboutIt(t *testing.T) {
	w := newWorld(t)
	owner := w.member("owner")
	w.run()
	made := w.create(owner, "owner", "transfer")
	if _, e := w.finance.Decide(w.ctx, w.as(owner, "owner"), made.ID, "approved", "mine"); e != nil {
		t.Fatal(e)
	}
	w.settled()
	if n := w.list(owner); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

func TestNobodyIsAskedToApproveTheirOwnRequest(t *testing.T) {
	w := newWorld(t)
	asker, other := w.member("maker"), w.member("checker")
	w.create(asker, "maker", "transfer")
	// Made a checker before the worker got to it.
	w.exec("update cufs.memberships set role='checker' where subject=$1", asker.id)
	done := w.create(other, "maker", "transfer")
	w.decide(asker, done.ID, "approved") // already decided: nothing left to ask
	w.run()
	w.settled()
	if n := w.topic(asker, "approvals"); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
	if n := w.topic(other, "approvals"); len(n) != 1 {
		t.Fatalf("%+v", n)
	}
}

func TestRedeliveryTellsPeopleOnce(t *testing.T) {
	w := newWorld(t)
	maker, checker := w.member("maker"), w.member("checker")
	x := w.create(maker, "maker", "transfer")
	w.run()
	w.settled()
	var args []byte
	if e := w.admin.QueryRow(w.ctx, "select args from river_job where args->'event'->>'aggregate_id'=$1", x.ID).Scan(&args); e != nil {
		t.Fatal(e)
	}
	id := w.list(checker)[0].ID
	for range 3 {
		w.exec("insert into river_job(args,kind,max_attempts,queue,state) values($1,'cufs_event_observe_v1',3,'default','available')", args)
		w.exec("insert into river_job(args,kind,max_attempts,queue,state) values(jsonb_build_object('notification_id',$1::text),'notification_email_v1',3,'email','available')", id)
	}
	w.settled()
	if n, m := w.list(checker), w.mail.to(checker.email); len(n) != 1 || len(m) != 1 || w.emailState(checker, "approvals") != "sent" {
		t.Fatalf("%+v %+v", n, m)
	}
}

func TestChoosingWhichEmailsToGet(t *testing.T) {
	w := newWorld(t)
	owner, maker, checker := w.member("owner"), w.member("maker"), w.member("checker")
	for p, s := range map[person]store.Setting{owner: {Topic: "payments", Email: true}, checker: {Topic: "approvals", Email: false}} {
		if e := w.accounts.Set(w.ctx, p.id, s); e != nil {
			t.Fatal(e)
		}
	}
	if e := w.accounts.Set(w.ctx, checker.id, store.Setting{Topic: "security", Email: false}); e != store.ErrNotFound {
		t.Fatal("security emails were switched off", e)
	}
	got, e := w.accounts.Settings(w.ctx, checker.id)
	if e != nil || !slices.Equal(got, []store.Setting{{Topic: "approvals"}, {Topic: "decisions", Email: true}, {Topic: "payments"}, {Topic: "team", Email: true}}) {
		t.Fatal(got, e)
	}
	w.run()
	w.create(maker, "maker", "refund")
	w.settled()
	if len(w.list(checker)) != 1 || len(w.mail.to(checker.email)) != 0 {
		t.Fatal("muted means no email, but still in the app")
	}
	// Two jobs send these, so either can be first.
	has := func(subject string) bool {
		return slices.ContainsFunc(w.mail.to(owner.email), func(m mail.Message) bool { return m.Subject == subject })
	}
	if m := w.mail.to(owner.email); len(m) != 2 || !has("Payment confirmed") || !has("A refund needs your approval") {
		t.Fatalf("%+v", m)
	}
}

func TestLeavingAShopEndsItsMessages(t *testing.T) {
	w := newWorld(t)
	maker, checker := w.member("maker"), w.member("checker")
	w.create(maker, "maker", "transfer")
	w.run()
	w.settled()
	n := w.list(checker)
	w.exec("update cufs.memberships set active=false where subject=$1", checker.id)
	if left, unread, e := w.accounts.Notifications(w.ctx, checker.id, 50, 0); e != nil || len(left) != 0 || unread != 0 {
		t.Fatal(left, unread, e)
	}
	// An email still waiting when the person left is not sent.
	w.exec("update cufs.notifications set email_state='queued' where id=$1", n[0].ID)
	work(t, w, n[0].ID, 1, w.mail)
	if m := w.mail.to(checker.email); len(m) != 1 {
		t.Fatalf("%+v", m)
	}
}

func work(t *testing.T, w *world, id string, attempt int, m jobs.Mailer) error {
	t.Helper()
	x := &jobs.EmailWorker{Pool: w.worker, Mail: m, WebURL: web}
	return x.Work(w.ctx, &river.Job[jobs.Email]{JobRow: &rivertype.JobRow{ID: 7, Attempt: attempt, MaxAttempts: 8, CreatedAt: time.Now()}, Args: jobs.Email{NotificationID: id}})
}

type answer struct{ error }

func (a answer) Send(context.Context, mail.Message) error { return a.error }

func TestWhenTheEmailProviderHasAProblem(t *testing.T) {
	w := newWorld(t)
	p := w.member("checker")
	var snooze *river.JobSnoozeError
	var stop *river.JobCancelError
	down := telemetry.SafeError("down")
	for name, x := range map[string]struct {
		answer  error
		attempt int
		state   string
		want    func(error) bool
	}{
		"busy waits without using a try": {mail.ErrBusy, 8, "queued", func(e error) bool { return errors.As(e, &snooze) }},
		"refused stops at once":          {mail.ErrRefused, 1, "failed", func(e error) bool { return errors.As(e, &stop) }},
		"down is tried again":            {down, 1, "queued", func(e error) bool { return errors.Is(e, down) }},
		"down for too long gives up":     {down, 8, "failed", func(e error) bool { return errors.Is(e, down) }},
		"works":                          {nil, 3, "sent", func(e error) bool { return e == nil }},
	} {
		var id, state string
		if e := w.admin.QueryRow(w.ctx, "insert into cufs.notifications(account_id,event_id,topic,title,body,link,email_state) values($1,gen_random_uuid(),'security','T','B','/forgot-password','queued') returning id::text", p.id).Scan(&id); e != nil {
			t.Fatal(e)
		}
		if e := work(t, w, id, x.attempt, answer{x.answer}); !x.want(e) {
			t.Errorf("%s: %v", name, e)
		}
		if e := w.admin.QueryRow(w.ctx, "select email_state from cufs.notifications where id=$1", id).Scan(&state); e != nil || state != x.state {
			t.Errorf("%s: %s %v", name, state, e)
		}
	}
	if n := w.list(p); len(n) != 5 {
		t.Fatal("a failed email must not hide the message in the app")
	}

	// Through the real queue: one failure, then delivered, with nothing private in the log.
	maker := w.member("maker")
	w.mail.fail[p.email] = 1
	w.run()
	w.create(maker, "maker", "transfer")
	w.settled()
	if m := w.mail.to(p.email); len(m) != 1 {
		t.Fatalf("%+v", m)
	}
	if s := w.log.String(); !strings.Contains(s, "provider down") || strings.Contains(s, p.email) {
		t.Fatal(s)
	}
}

const chosen, better = "river stone lamp 42", "another long phrase"

var code = regexp.MustCompile("^" + web + "/set-password#code=([A-Z2-7]{52})$")

func TestForgottenPasswordAndNewDevice(t *testing.T) {
	w := newWorld(t)
	p := w.member("")
	w.run()
	signIn := func(pass, device string) error {
		_, e := w.signIn(p, pass, device)
		return e
	}
	reset := func(pass string) {
		t.Helper()
		before := len(w.mail.to(p.email))
		if e := w.accounts.RequestPassword(w.ctx, p.email); e != nil {
			t.Fatal(e)
		}
		w.wait("the link", func() bool { return len(w.mail.to(p.email)) == before+1 })
		m := w.mail.to(p.email)[before]
		found := code.FindStringSubmatch(m.Link)
		if found == nil || m.Subject != "Choose a new password" || strings.Contains(m.Text, found[1]) {
			t.Fatalf("%+v", m)
		}
		var stored int
		if e := w.admin.QueryRow(w.ctx, "select (select count(*) from river_job where args::text like '%'||$1||'%' or errors::text like '%'||$1||'%' or args::text like '%'||$2||'%')+(select count(*) from cufs.password_codes where code_hash=$1)", found[1], p.email).Scan(&stored); e != nil || stored != 0 {
			t.Fatal("the code or address was stored", stored, e)
		}
		if e := w.accounts.SetPassword(w.ctx, found[1], pass); e != nil {
			t.Fatal(e)
		}
		if e := w.accounts.SetPassword(w.ctx, found[1], "a third long phrase"); e != store.ErrCodeInvalid {
			t.Fatal("the link worked twice", e)
		}
		w.wait("the warning", func() bool { return len(w.mail.to(p.email)) == before+2 })
		if m = w.mail.to(p.email)[before+1]; m.Subject != "Your password was changed" || m.Button != "This was not me" || m.Link != web+"/forgot-password" {
			t.Fatalf("%+v", m)
		}
	}
	reset(chosen)
	reset(better)
	laptop, phone := store.NewSecret(), store.NewSecret()
	for _, device := range []string{laptop, laptop, phone, phone, laptop} { // only the first phone sign-in is news
		if e := signIn(better, device); e != nil {
			t.Fatal(e)
		}
	}
	if signIn("wrong", store.NewSecret()) != store.ErrWrongLogin {
		t.Fatal("wrong password accepted")
	}
	w.wait("the alert", func() bool { return len(w.mail.to(p.email)) == 5 })
	time.Sleep(300 * time.Millisecond)
	if m := w.mail.to(p.email); len(m) != 5 || m[4].Subject != "New sign-in to your account" || m[4].Settings != "" || m[4].Facts[0] != [2]string{"Device", "Chrome on Windows"} {
		t.Fatalf("%+v", m)
	}
	if n := w.list(p); len(n) != 3 || n[0].MerchantID != "" || n[0].Topic != "security" {
		t.Fatalf("%+v", n)
	}
	if s := w.log.String(); strings.Contains(s, "job failed") {
		t.Fatal(s)
	}
}

// Every change to the second step is told to the person, in case it was somebody else.
func TestSecondStepWarnings(t *testing.T) {
	w := newWorld(t)
	p := w.member("")
	code := store.NewSecret()
	w.exec("insert into cufs.password_codes(code_hash,account_id,expires_at) values($1,$2,now()+interval '1 hour')", store.Digest(code), p.id)
	if e := w.accounts.SetPassword(w.ctx, code, chosen); e != nil {
		t.Fatal(e)
	}
	w.run()
	device := store.NewSecret()
	session, e := w.signIn(p, chosen, device)
	if e != nil {
		t.Fatal(e)
	}
	secret, e := w.accounts.StartAuthenticator(w.ctx, session, p.id)
	if e != nil {
		t.Fatal(e)
	}
	backup, e := w.accounts.ConfirmAuthenticator(w.ctx, session, p.id, secondstep.Code(secret, secondstep.StepAt(time.Now())))
	if e != nil {
		t.Fatal(e)
	}
	enter := func(codes ...string) (e error) {
		t.Helper()
		_, _, step, e := w.accounts.SignIn(w.ctx, p.email, chosen, device, "Chrome on Windows")
		if e != nil || step.Method != "app" {
			t.Fatal(step, e)
		}
		for _, c := range codes {
			g, e2 := w.accounts.Try(w.ctx, step.Token)
			if e2 != nil {
				return e2
			}
			_, e = w.accounts.Finish(w.ctx, g, c, store.NewSecret(), store.Device{Value: device, Browser: "Chrome on Windows"})
		}
		return e
	}
	if e = enter(backup[0]); e != nil {
		t.Fatal(e)
	}
	if e = enter("1", "2", "3", "4", "5"); e != store.ErrCodeWrong {
		t.Fatal(e)
	}
	if e = w.accounts.RemoveAuthenticator(w.ctx, session); e != nil {
		t.Fatal(e)
	}
	want := []string{"Authenticator app added", "Authenticator app removed", "A backup code was used", "Someone may know your password", "Your password was changed"}
	w.wait("the warnings", func() bool { return len(w.mail.to(p.email)) == len(want) })
	var got []string
	for _, m := range w.mail.to(p.email) {
		got = append(got, m.Subject)
		if m.Button != "This was not me" || m.Link != web+"/forgot-password" || m.Text == "" {
			t.Errorf("%+v", m)
		}
	}
	if slices.Sort(got); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Fatal(got)
	}
	if n := len(w.mail.codes(p.email)); n != 1 {
		t.Fatal(n, "codes were emailed to somebody with an app")
	}
	// A code that comes too late is not sent at all.
	if _, _, step, e := w.accounts.SignIn(w.ctx, p.email, chosen, store.NewSecret(), ""); e != nil || step.Method != "email" {
		t.Fatal(step, e)
	}
	w.wait("the code", func() bool { return len(w.mail.codes(p.email)) == 2 })
	w.exec("update cufs.challenges set created_at=now()-interval '11 minutes' where account_id=$1", p.id)
	var id string
	if e = w.admin.QueryRow(w.ctx, "select id::text from cufs.challenges where account_id=$1 and method='email' and used_at is null", p.id).Scan(&id); e != nil {
		t.Fatal(e)
	}
	worker := jobs.StepCodeWorker{Pool: w.worker, Mail: w.mail, Steps: testdb.Steps()}
	if e = worker.Work(w.ctx, &river.Job[jobs.StepCode]{JobRow: &rivertype.JobRow{}, Args: jobs.StepCode{ID: id}}); e != nil || len(w.mail.codes(p.email)) != 2 {
		t.Fatal("a late code was sent", e)
	}
	if s := w.log.String(); strings.Contains(s, "job failed") {
		t.Fatal(s)
	}
}

var joinLink = regexp.MustCompile("^" + web + "/join#code=([A-Z2-7]{52})$")

func TestTeamEmails(t *testing.T) {
	w := newWorld(t)
	owner, second := w.member("owner"), w.member("owner")
	w.run()
	// An owner with a fresh session, as after signing in.
	session := store.NewSecret()
	w.exec("insert into cufs.sessions(token_hash,account_id,expires_at,verified_at) values($1,$2,now()+interval '1 hour',now())", store.Digest(session), owner.id)
	invite := func(email string, emails int) mail.Message {
		t.Helper()
		if e := w.accounts.InviteMember(w.ctx, session, w.shop, email, "checker"); e != nil {
			t.Fatal(e)
		}
		w.wait("the invitation", func() bool { return len(w.mail.to(email)) == emails })
		m := w.mail.to(email)[emails-1]
		if m.Subject != "You are invited to a shop" || !joinLink.MatchString(m.Link) || !slices.Contains(m.Facts, [2]string{"Invited by", owner.email}) || !slices.Contains(m.Facts, [2]string{"Your role", "Finance approver"}) {
			t.Fatalf("%+v", m)
		}
		return m
	}
	email := strings.ToLower(testdb.Key()) + "@example.test"
	// A shop's name can hold anything, so one that a mail app would make clickable is left out.
	for _, name := range []string{"Win at evil.example/now", "www evil", "a@b", "Ada & Co. Stores"} {
		shown := name == "Ada & Co. Stores"
		w.exec("update cufs.tenants set name=$1 where id=$2", name, w.shop)
		n := len(w.mail.to(email)) + 1
		if m := invite(email, n); slices.Contains(m.Facts, [2]string{"Shop", name}) != shown || strings.Contains(m.Subject+m.Text+m.Note, name) {
			t.Fatalf("%+v", m)
		}
	}
	all := w.mail.to(email)
	code := joinLink.FindStringSubmatch(all[len(all)-1].Link)[1]
	if _, e := w.accounts.OpenInvitation(w.ctx, joinLink.FindStringSubmatch(all[0].Link)[1]); e != store.ErrCodeInvalid {
		t.Fatal("a replaced link still works", e)
	}
	var stored int
	if e := w.admin.QueryRow(w.ctx, "select count(*) from river_job where args::text like '%'||$1||'%' or args::text like '%'||$2||'%'", code, email).Scan(&stored); e != nil || stored != 0 {
		t.Fatal("the code or address was stored", stored, e)
	}
	in, e := w.accounts.AcceptInvitation(w.ctx, code, chosen, store.NewSecret(), "Chrome")
	if e != nil || in.Token == "" {
		t.Fatal(e)
	}
	one := func(p person, n int, subject, body, link string) {
		t.Helper()
		w.wait(subject, func() bool { return len(w.mail.to(p.email)) == n })
		if m := w.mail.to(p.email)[n-1]; m.Subject != subject || m.Text != strings.ReplaceAll(body, "$", email) || m.Link != web+link || m.Button == "This was not me" {
			t.Fatalf("%+v", m)
		}
	}
	for _, p := range []person{owner, second} {
		one(p, 1, "Someone joined your shop", "$ joined Ada & Co. Stores as Finance approver.", "/team")
	}
	members, _, e := w.accounts.Team(w.ctx, session, w.shop)
	if e != nil || len(members) != 3 {
		t.Fatal(members, e)
	}
	p := person{email: email}
	for _, m := range members {
		if m.Email == email {
			p.id = m.ID
		}
	}
	if e = w.accounts.ChangeMember(w.ctx, session, w.shop, p.id, "auditor"); e != nil {
		t.Fatal(e)
	}
	n := len(all)
	one(p, n+1, "Your role has changed", "Your role at Ada & Co. Stores is now Auditor.", "/overview")
	one(second, 2, "A role in your shop has changed", owner.email+" made $ Auditor at Ada & Co. Stores.", "/team")
	if e = w.accounts.ChangeMember(w.ctx, session, w.shop, p.id, ""); e != nil {
		t.Fatal(e)
	}
	// They are told, although they can no longer see anything of the shop.
	one(p, n+2, "You were removed from a shop", "You can no longer open Ada & Co. Stores.", "/overview")
	one(second, 3, "Someone was removed from your shop", owner.email+" removed $ from Ada & Co. Stores.", "/team")
	if x := w.list(p); len(x) != 1 || x[0].MerchantID != "" || x[0].Title != "You were removed from a shop" {
		t.Fatalf("%+v", x)
	}
	if got := w.mail.to(owner.email); len(got) != 1 { // what the owner did needs no news
		t.Fatalf("%+v", got)
	}

	// A cancelled invitation is not sent, and the emails can be switched off.
	if e = w.accounts.InviteMember(w.ctx, session, w.shop, strings.ToLower(testdb.Key())+"@example.test", "maker"); e != nil {
		t.Fatal(e)
	}
	_, invited, e := w.accounts.Team(w.ctx, session, w.shop)
	if e != nil || len(invited) != 1 {
		t.Fatal(invited, e)
	}
	if e = w.accounts.CancelInvitation(w.ctx, session, w.shop, invited[0].ID); e != nil {
		t.Fatal(e)
	}
	before := len(w.mail.to(invited[0].Email))
	worker := jobs.InvitationWorker{Pool: w.worker, Mail: w.mail, WebURL: web}
	if e = worker.Work(w.ctx, &river.Job[jobs.Invitation]{JobRow: &rivertype.JobRow{}, Args: jobs.Invitation{ID: invited[0].ID}}); e != nil || len(w.mail.to(invited[0].Email)) > max(before, 1) {
		t.Fatal("a cancelled invitation was sent", e)
	}
	if s := w.log.String(); strings.Contains(s, "job failed") {
		t.Fatal(s)
	}
}

// Even a taken-over worker cannot open accounts: it can make codes only for people who just asked for one.
func TestTheWorkerCannotMakeCodesByItself(t *testing.T) {
	w := newWorld(t)
	p := w.member("")
	event := func(action, age string) (id string) {
		if e := w.admin.QueryRow(w.ctx, "insert into cufs.account_events(account_id,action,happened_at) values($1,$2,now()-$3::text::interval) returning id::text", p.id, action, age).Scan(&id); e != nil {
			t.Fatal(e)
		}
		return id
	}
	for _, x := range []struct {
		action, age string
		want        bool
	}{{"password_requested", "1 minute", true}, {"password_requested", "61 minutes", false}, {"signed_in", "1 minute", false}, {"account_invited", "1 minute", false}} {
		var ok bool
		if e := w.worker.QueryRow(w.ctx, "select cufs.email_password_code($1,$2)", event(x.action, x.age), store.Digest(store.NewSecret())).Scan(&ok); e != nil || ok != x.want {
			t.Error(x, ok, e)
		}
	}
	for _, q := range []string{"select 1 from cufs.notifications", "select 1 from cufs.accounts", "select 1 from cufs.devices", "insert into cufs.account_events(account_id,action) values(null,'password_requested')",
		"select cufs.request_password('x@example.test')", "select * from cufs.my_notifications(gen_random_uuid(),1,0)"} {
		if _, e := w.worker.Exec(w.ctx, q); testdb.Code(e) != "42501" {
			t.Errorf("worker: %s: %v", q, e)
		}
	}
	for _, q := range []string{"select 1 from cufs.notifications", "select 1 from cufs.notification_settings", "select * from cufs.visible_notifications(gen_random_uuid())",
		"select cufs.email_password_code(gen_random_uuid(),'x')", "select * from cufs.notification_mail(gen_random_uuid())", "select cufs.clean_up()"} {
		if _, e := testdb.API(t).Exec(w.ctx, q); testdb.Code(e) != "42501" {
			t.Errorf("API: %s: %v", q, e)
		}
	}
}

func TestCleanUpKeepsWhatIsStillUseful(t *testing.T) {
	w := newWorld(t)
	p := w.member("")
	for _, age := range []string{"1 day", "179 days", "181 days"} {
		w.exec("insert into cufs.notifications(account_id,event_id,topic,title,body,link,email_state,created_at) values($1,gen_random_uuid(),'security',$2,'B','/x','sent',now()-$2::text::interval)", p.id, age)
	}
	if e := (&jobs.CleanUpWorker{Pool: w.worker}).Work(w.ctx, nil); e != nil {
		t.Fatal(e)
	}
	if n := w.list(p); len(n) != 2 || n[1].Title != "179 days" {
		t.Fatalf("%+v", n)
	}
}

// A problem while writing notifications must undo the receipt too, or the retry would skip them.
func TestAllOrNothing(t *testing.T) {
	w := newWorld(t)
	maker, checker := w.member("maker"), w.member("checker")
	x := w.create(maker, "maker", "transfer")
	var job jobs.Deliver
	if e := w.admin.QueryRow(w.ctx, "select args->'event' from river_job where args->'event'->>'aggregate_id'=$1", x.ID).Scan(&job.Event); e != nil {
		t.Fatal(e)
	}
	queue, e := jobs.Inserter(w.worker)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	cancel()
	worker := &jobs.Worker{Pool: w.worker, Queue: queue}
	if worker.Work(ctx, &river.Job[jobs.Deliver]{Args: job}) == nil {
		t.Fatal("a stopped job reported success")
	}
	receipts := func() (n int) {
		if e := store.Scoped(w.ctx, w.admin, w.shop, func(tx pgx.Tx) error {
			return tx.QueryRow(w.ctx, "select count(*) from cufs.event_receipts").Scan(&n)
		}); e != nil {
			t.Fatal(e)
		}
		return n
	}
	if receipts() != 0 || len(w.list(checker)) != 0 {
		t.Fatal("half a job was saved")
	}
	if e = worker.Work(w.ctx, &river.Job[jobs.Deliver]{Args: job}); e != nil || receipts() != 1 || len(w.list(checker)) != 1 {
		t.Fatal(e)
	}
}

func TestSignUpEmails(t *testing.T) {
	w := newWorld(t)
	known, disabled := w.member(""), w.member("")
	w.exec("update cufs.accounts set active=false where id=$1", disabled.id)
	fresh := strings.ToLower(testdb.Key()) + "@example.test"
	w.mail.fail[fresh] = 1 // the first try fails, so a second link is made
	w.run()
	for _, email := range []string{disabled.email, known.email, fresh} {
		if e := w.accounts.SignUp(w.ctx, "Visit evil.example", email, chosen); e != nil {
			t.Fatal(e)
		}
	}
	w.wait("both emails", func() bool { return len(w.mail.to(known.email)) == 1 && len(w.mail.to(fresh)) == 1 })
	if m := w.mail.to(known.email)[0]; m.Subject != "You already have an account" || m.Link != web+"/login" {
		t.Fatalf("%+v", m)
	}
	m := w.mail.to(fresh)[0]
	link := regexp.MustCompile("^" + web + "/confirm#code=([A-Z2-7]{52})$").FindStringSubmatch(m.Link)
	if link == nil || strings.Contains(m.Subject+m.Text+m.Note, "evil") {
		t.Fatalf("%+v", m)
	}
	if _, _, e := w.accounts.ConfirmSignUp(w.ctx, link[1], chosen, store.NewSecret(), "Chrome on Windows"); e != nil {
		t.Fatal(e)
	}
	var stored int
	if e := w.admin.QueryRow(w.ctx, "select count(*) from river_job where args::text like '%'||$1||'%' or args::text like '%'||$2||'%'", link[1], fresh).Scan(&stored); e != nil || stored != 0 {
		t.Fatal("the code or address is in a job", stored, e)
	}
	if len(w.mail.to(disabled.email)) != 0 {
		t.Fatal("a disabled account was written to")
	}
}
