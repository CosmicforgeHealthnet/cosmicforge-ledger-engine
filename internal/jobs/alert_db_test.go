package jobs_test

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/jobs"
	"github.com/cosmicforge-fintech/cufs/internal/provider"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/riverqueue/river"
)

const alertTo = "people@example.test"

// lookNow lets the worker look once, and returns the last email if there was a new one.
func (w *world) lookNow(backupAge time.Duration) string {
	w.t.Helper()
	before := len(w.mail.to(alertTo))
	w.look0()
	x := &jobs.AlertWorker{Pool: w.worker, Mail: w.mail, To: alertTo, BackupAge: backupAge, Log: slog.New(slog.NewTextHandler(w.log, nil))}
	if e := x.Work(w.ctx, &river.Job[jobs.Look]{}); e != nil {
		w.t.Fatal(e)
	}
	all := w.mail.to(alertTo)
	if len(all) == before {
		return ""
	}
	var out strings.Builder
	for _, f := range all[len(all)-1].Facts {
		out.WriteString(f[0] + ": " + f[1] + "\n")
	}
	return out.String()
}

// look0 remembers when the look began, by the clock of the database.
func (w *world) look0() {
	w.t.Helper()
	if e := w.admin.QueryRow(w.ctx, "select clock_timestamp()").Scan(&w.looked); e != nil {
		w.t.Fatal(e)
	}
}

// past changes times and states that the guards protect. Only the owner of the tables can do this.
func (w *world) past(sql string) {
	w.t.Helper()
	toggle := func(how string) (out string) {
		for _, table := range []string{"intents", "executions", "plans", "plan_steps"} {
			out += "alter table cufs." + table + " " + how + " trigger user;"
		}
		return out
	}
	w.scopedExec(toggle("disable") + sql + ";" + toggle("enable"))
}

// told moves the time of every message into the past.
func (w *world) told(ago string) {
	w.exec("update cufs.alerts set told_at=now()-$1::interval where told_at is not null", ago)
}

// alerted lists what this shop's records are reported for. Other tests leave their own.
func (w *world) alerted(subject string) (kinds []string) {
	w.t.Helper()
	rows, e := w.admin.Query(w.ctx, "select kind from cufs.alerts where subject like $1||'%' and seen_at>=$2 order by 1", subject, w.looked)
	if e != nil {
		w.t.Fatal(e)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if e = rows.Scan(&k); e != nil {
			w.t.Fatal(e)
		}
		kinds = append(kinds, k)
	}
	return kinds
}

func TestAPersonIsToldOnceAndRemindedDaily(t *testing.T) {
	w := newWorld(t)
	w.lookNow(0) // what other tests left is told here
	w.exec("delete from cufs.alerts")
	w.mail.fail[alertTo] = 1
	i := w.approved()
	b := &bank{execute: silent, verify: silent}
	for range 5 {
		if e := w.try(b, i.ID); !waits(e) {
			t.Fatal(e)
		}
	}
	w.lookNowFails(i.ID) // five tries are not yet a problem; the provider of email is down, if there was anything to tell
	w.mail.fail[alertTo] = 0
	if e := w.try(b, i.ID); !waits(e) {
		t.Fatal(e)
	}

	w.mail.fail[alertTo] = 1
	x := &jobs.AlertWorker{Pool: w.worker, Mail: w.mail, To: alertTo, Log: slog.New(slog.NewTextHandler(w.log, nil))}
	if x.Work(w.ctx, &river.Job[jobs.Look]{}) == nil {
		t.Fatal("a message that was not sent counts as told")
	}
	first := w.lookNow(0)
	if !strings.Contains(first, "without a final answer") || !strings.Contains(w.log.String(), "unanswered_payout") {
		t.Fatal(first)
	}
	if got := w.alerted(i.ID); !slices.Equal(got, []string{"unanswered_payout"}) {
		t.Fatal(got)
	}
	for _, m := range w.mail.to(alertTo) { // it goes outside: no shop, no amount
		if text := m.Text + first; strings.Contains(text, "Ada") || strings.Contains(text, "₦") {
			t.Fatal(text)
		}
	}
	if again := w.lookNow(0); again != "" {
		t.Fatal("told twice: " + again)
	}
	w.told("23 hours")
	if again := w.lookNow(0); again != "" {
		t.Fatal("reminded too early: " + again)
	}
	w.told("25 hours")
	if w.lookNow(0) == "" {
		t.Fatal("no reminder")
	}

	// News comes at once, but not more often than every hour.
	second := w.approved()
	for range 6 {
		if e := w.try(b, second.ID); !waits(e) {
			t.Fatal(e)
		}
	}
	if early := w.lookNow(0); early != "" {
		t.Fatal(early)
	}
	w.told("61 minutes")
	if news := w.lookNow(0); !strings.Contains(news, second.ID) && !strings.Contains(news, "and more") {
		t.Fatal(news)
	}

	// Solved: no longer reported.
	b.verify = says(provider.Succeeded, "")
	for _, id := range []string{i.ID, second.ID} {
		if e := w.try(b, id); e != nil {
			t.Fatal(e)
		}
	}
	w.told("25 hours")
	w.lookNow(0)
	if got := append(w.alerted(i.ID), w.alerted(second.ID)...); len(got) != 0 {
		t.Fatal(got)
	}
}

// lookNowFails looks while the email provider may be down: whatever others left does not matter, this request is not reported.
func (w *world) lookNowFails(id string) {
	w.t.Helper()
	w.look0()
	x := &jobs.AlertWorker{Pool: w.worker, Mail: w.mail, To: alertTo, Log: slog.New(slog.NewTextHandler(w.log, nil))}
	_ = x.Work(w.ctx, &river.Job[jobs.Look]{})
	if got := w.alerted(id); len(got) != 0 {
		w.t.Fatal(got)
	}
}

func TestEverythingThatStandsStillIsFound(t *testing.T) {
	w := newWorld(t)
	owner := w.member("owner")
	w.member("checker")
	silence := &bank{execute: silent, verify: silent}

	w.account(owner)
	s := w.settling(owner, 1000, "1000")
	for range 6 {
		if e := w.settle(silence, s.ID); !waits(e) {
			t.Fatal(e)
		}
	}

	// A payment held for a decision is told at once; one that nobody works on, after an hour.
	m, limit := store.Merchants{Pool: w.admin}, int64(1000)
	if e := m.SetRiskRule(w.ctx, w.shop, financial.RiskRule{Kind: "refund", ReviewOver: &limit}, "Test"); e != nil {
		t.Fatal(e)
	}
	held := w.approved()
	if e := w.try(silence, held.ID); !waits(e) || w.state(held.ID).Hold != "in_review" {
		t.Fatal(e, w.state(held.ID).Hold)
	}
	limit = 1_000_000_000
	if e := m.SetRiskRule(w.ctx, w.shop, financial.RiskRule{Kind: "refund", ReviewOver: &limit}, "Test"); e != nil {
		t.Fatal(e)
	}
	lost, sentAndLost := w.approved(), w.approved()
	if e := w.try(silence, sentAndLost.ID); !waits(e) {
		t.Fatal(e)
	}

	var job string
	if e := w.admin.QueryRow(w.ctx, `insert into river_job(kind,args,state,max_attempts,attempt,finalized_at,queue,priority) values('test_job_v1','{}','discarded',1,1,now(),'default',1) returning id::text`).Scan(&job); e != nil {
		t.Fatal(e)
	}

	w.lookNow(time.Hour)
	for id, want := range map[string][]string{held.ID: {"held_payment"}, lost.ID: nil, sentAndLost.ID: nil, s.ID: {"unanswered_settlement"}, "test_job_v1 " + job: {"failed_job"}} {
		if got := w.alerted(id); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
	// Two hours later.
	w.past("update cufs.intents set updated_at=now()-interval '2 hours' where id='" + lost.ID + "' or id='" + held.ID + "'; update cufs.executions set next_try_at=now()-interval '2 hours' where intent_id='" + sentAndLost.ID + "'")
	w.lookNow(time.Hour)
	for id, want := range map[string][]string{held.ID: {"held_payment"}, lost.ID: {"not_moving"}, sentAndLost.ID: {"not_moving"}} {
		if got := w.alerted(id); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
}

func TestPlansThatStandStill(t *testing.T) {
	w := newWorld(t)
	doctor := w.recipient()
	testdb.Fund(t, w.admin, w.shop, 50_000)
	p := w.plan(w.member("maker"), financial.PlanStep{Type: "payout", RecipientID: doctor, AmountMinor: 900})
	w.past("update cufs.plans set updated_at=now()-interval '2 hours' where id='" + p.ID + "'")
	w.lookNow(0)
	if got := w.alerted(p.ID); len(got) != 0 { // its step was approved just now
		t.Fatal(got)
	}
	_, steps := w.look(p.ID)
	w.past("update cufs.intents set state='succeeded' where id='" + steps[0].IntentID + "'")
	w.lookNow(0)
	if got := w.alerted(p.ID); !slices.Equal(got, []string{"not_moving"}) {
		t.Fatal(got)
	}
	w.past("update cufs.plans set state='needs_attention',updated_at=now() where id='" + p.ID + "'")
	w.lookNow(0)
	if got := w.alerted(p.ID); !slices.Equal(got, []string{"plan_needs_attention"}) {
		t.Fatal(got)
	}
	w.past("update cufs.plans set state='undoing' where id='" + p.ID + "'; update cufs.plan_steps set state='undoing',undo_attempts=6,undo_next_at=now()+interval '1 hour' where plan_id='" + p.ID + "'")
	w.lookNow(0)
	if got := w.alerted(p.ID); !slices.Equal(got, []string{"unanswered_return"}) {
		t.Fatal(got)
	}
	w.past("update cufs.plans set state='succeeded' where id='" + p.ID + "'; update cufs.plan_steps set state='done',undo_attempts=0,undo_next_at=null where plan_id='" + p.ID + "'")
}

func TestAnOldBackupIsNoticed(t *testing.T) {
	w := newWorld(t)
	old := func(age time.Duration) bool {
		w.lookNow(age)
		return len(w.alerted("backup")) == 1
	}
	// The clock starts with the layout itself, which this database got minutes ago.
	if old(0) || old(24*time.Hour) || !old(time.Microsecond) {
		t.Fatal("wrong before the first backup")
	}
	w.exec("insert into cufs.backups(file,bytes,sha256,tables) values('test-'||gen_random_uuid(),1,repeat('a',64),1)")
	time.Sleep(time.Second)
	if old(time.Hour) || !old(time.Second) {
		t.Fatal("wrong after a backup")
	}
}
