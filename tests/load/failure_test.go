package load

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/testdb"
)

// insist asks again with the same key until an answer comes, as a careful shop's server does. busy counts the tries that failed.
func (s *system) insist(x *shop, busy *atomic.Int64, role, path, key string, body any) (int, map[string]any) {
	who := x.turn.Add(1)
	for end := time.Now().Add(2 * time.Minute); ; {
		status, out := s.askAt(s.at[s.turn.Add(1)%int64(len(s.at))], x, role, who, "POST", path, key, body)
		if status != 0 && status != 429 && status < 500 {
			return status, out
		}
		busy.Add(1)
		if time.Now().After(end) {
			return status, out
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// chain is one payment from its start to an approved refund. Every step that was answered must still be true at the end.
func (s *system) chain(x *shop, busy *atomic.Int64) {
	status, out := s.insist(x, busy, "maker", "/intents", testdb.Key(), map[string]any{"kind": "payment", "amount_minor": payment, "currency": "NGN", "reference": reference()})
	id, _ := out["id"].(string)
	if status != 200 && status != 201 {
		s.t.Errorf("payment: %d %v", status, out)
		return
	}
	if status, out = s.insist(x, busy, "sandbox_operator", "/intents/"+id+"/simulate-confirm", "", nil); status != 200 {
		s.t.Errorf("confirm: %d %v", status, out)
		return
	}
	x.put("confirmed", id)
	status, out = s.insist(x, busy, "maker", "/intents", testdb.Key(), map[string]any{"kind": "refund", "amount_minor": 1000, "currency": "NGN", "payment_id": id, "reference": reference()})
	refund, _ := out["id"].(string)
	if status != 200 && status != 201 {
		s.t.Errorf("refund: %d %v", status, out)
		return
	}
	// An approval whose answer got lost is refused the second time, because it counts already.
	if status, out = s.insist(x, busy, "checker", "/intents/"+refund+"/approve", "", map[string]string{"reason": "failure test"}); status != 200 && status != 409 {
		s.t.Errorf("approve: %d %v", status, out)
		return
	}
	x.put("approved", refund)
}

// probe asks one API ten times a second and remembers what it said and when.
type probe struct {
	mu  sync.Mutex
	all []sample
	at  []time.Time
}

func (p *probe) between(from, to time.Time) (ok, failed int, slowest time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, x := range p.all {
		if p.at[i].Before(from) || p.at[i].After(to) {
			continue
		}
		if slowest = max(slowest, x.took); x.status == 200 {
			ok++
		} else {
			failed++
		}
	}
	return
}

// TestFailures breaks one thing after another while payments go on: an API dies, the database and Redis are gone, the database is
// slow, and the worker dies with work in its hands.
func TestFailures(t *testing.T) {
	s := newSystem(t)
	var shops []*shop
	for range 8 {
		shops = append(shops, s.shop(4, funds))
	}
	stop, busy := make(chan struct{}), &atomic.Int64{}
	var all sync.WaitGroup
	all.Add(1)
	go func() {
		defer all.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond): // five chains of four requests a second
				all.Add(1)
				go func() { defer all.Done(); s.chain(shops[i%len(shops)], busy) }()
			}
		}
	}()
	p, watch := &probe{}, s.shop(8, 0)
	all.Add(1)
	go func() {
		defer all.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				from := time.Now()
				status, _ := s.askAt(s.at[1], watch, "auditor", watch.turn.Add(1), "GET", "/balances", "", nil)
				p.mu.Lock()
				p.all, p.at = append(p.all, sample{"probe", time.Since(from), status, nil}), append(p.at, from)
				p.mu.Unlock()
			}
		}
	}()
	// during breaks something for a while and returns how long the second API needed afterwards.
	during := func(what string, long time.Duration, breaks, heals func(), mustFail bool) {
		t.Helper()
		from := time.Now()
		breaks()
		time.Sleep(long)
		healed := time.Now()
		ok, failed, slowest := p.between(from.Add(500*time.Millisecond), healed)
		heals()
		back := s.until(15*time.Second, what+": answers again", func() bool { n, _, _ := p.between(healed, time.Now()); return n > 0 })
		t.Logf("%-28s %3d answers and %3d refusals meanwhile, the slowest %5.1f s; back after %.1f s", what, ok, failed, slowest.Seconds(), back.Seconds())
		if mustFail && (ok > 0 || failed == 0) {
			t.Errorf("%s: %d answers although nothing could be checked", what, ok)
		}
		if !mustFail && failed > 0 {
			t.Errorf("%s: the other API refused %d times", what, failed)
		}
		for _, x := range append(s.apis[1:], s.worker) {
			if what != "the worker dies" && !x.alive() {
				t.Fatalf("%s: a program ended\n%s", what, tail(x.log))
			}
		}
		time.Sleep(2 * time.Second)
	}
	eachDB := func(do func(*line)) func() {
		return func() {
			for _, x := range append(s.apis, s.worker) {
				do(x.db)
			}
		}
	}
	time.Sleep(3 * time.Second)
	during("one API dies", 4*time.Second, s.apis[0].kill, s.apis[0].start, false)
	during("the database is gone", 5*time.Second, eachDB((*line).cut), eachDB((*line).heal), true)
	during("Redis is gone", 5*time.Second, s.redis.cut, s.redis.heal, true)
	during("the database is slow", 6*time.Second, eachDB(func(x *line) { x.delay.Store(30) }), eachDB(func(x *line) { x.delay.Store(0) }), false)

	// The worker dies while it works: slowly enough that it certainly holds something.
	held := func() (n int) {
		if e := s.admin.QueryRow(s.ctx, "select count(*) from river_job where state='running' and queue='executions'").Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}
	s.worker.db.delay.Store(100)
	s.until(20*time.Second, "the worker holds a refund", func() bool { return held() > 0 })
	lost := 0
	during("the worker dies", 5*time.Second, func() { s.worker.kill(); lost = held() }, func() { s.worker.db.delay.Store(0); s.worker.start() }, false)
	if lost == 0 {
		t.Fatal("the worker held nothing when it died")
	}
	close(stop)
	all.Wait()
	t.Logf("requests that had to be repeated: %d", busy.Load())
	t.Logf("the worker died with %d refunds in its hands; everything was done %.0f s after the last request", lost, s.drained(6*time.Minute).Seconds())

	total := 0
	for _, x := range shops {
		s.books(x)
		for pool, state := range map[string]string{"confirmed": "sandbox_confirmed", "approved": "succeeded"} {
			ids := x.pools[pool]
			total += len(ids)
			if n := s.number(x, "select count(*) from cufs.intents where id=any($1::uuid[]) and state=$2", ids, state); n != int64(len(ids)) {
				t.Errorf("shop %s: %d were %s, but only %d still are", x.ID, len(ids), pool, n)
			}
		}
	}
	var dead int
	if e := s.admin.QueryRow(s.ctx, "select count(*) from river_job where state='discarded' and finalized_at>$1", s.started).Scan(&dead); e != nil || dead != 0 {
		t.Errorf("%d jobs were given up: %v", dead, e)
	}
	t.Logf("%d confirmed payments and finished refunds, each exactly once", total)
}
