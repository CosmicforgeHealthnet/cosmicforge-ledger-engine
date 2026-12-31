package load

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
)

// The targets proposed for the pilot: this many requests a second all the time, and in a burst, with 95 of 100 answers within half a second.
const (
	sustained = 50
	burst     = 100
	target    = 500 * time.Millisecond
	statement = 3 * time.Second // for a bank statement of 300 lines, which is compared with the ledger before the answer
	payment   = 100_000
	funds     = 1_000_000_000
)

type sample struct {
	what   string
	took   time.Duration
	status int
	code   any
}

// meter keeps every answer. limit is what 95 of 100 of them must stay within.
type meter struct {
	limit time.Duration
	mu    sync.Mutex
	all   []sample
	slow  map[string]int
}

func (m *meter) add(x sample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.all = append(m.all, x)
	if x.took > m.limit {
		if m.slow == nil {
			m.slow = map[string]int{}
		}
		m.slow[time.Now().Add(-x.took).UTC().Format("15:04:05")]++ // to compare with the logs of the database
	}
}
func at(sorted []time.Duration, share float64) time.Duration {
	return sorted[min(len(sorted)-1, int(share*float64(len(sorted))))].Round(100 * time.Microsecond)
}

// report prints the figures and checks them against the target.
func (m *meter) report(t *testing.T, name string, took time.Duration) {
	t.Helper()
	groups, bad, failed := map[string][]time.Duration{}, map[string]int{}, 0
	for _, x := range m.all {
		groups[x.what], groups["all"] = append(groups[x.what], x.took), append(groups["all"], x.took)
		if x.status < 200 || x.status > 299 {
			bad[fmt.Sprintf("%s: %d %v", x.what, x.status, x.code)]++
			failed++
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "\n%s: %d requests in %.0f s, %.1f a second, %d failed\n%-20s %8s %10s %10s %10s %10s\n", name, len(m.all), took.Seconds(), float64(len(m.all))/took.Seconds(), failed, "", "requests", "p50", "p95", "p99", "slowest")
	names := []string{}
	for k := range groups {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		g := groups[k]
		slices.Sort(g)
		fmt.Fprintf(&out, "%-20s %8d %10s %10s %10s %10s\n", k, len(g), at(g, .5), at(g, .95), at(g, .99), g[len(g)-1].Round(100*time.Microsecond))
		if p := at(g, .95); p > m.limit {
			t.Errorf("%s, %s: 95 of 100 answers took up to %s, more than %s", name, k, p, m.limit)
		}
	}
	t.Log(out.String())
	if len(m.slow) > 0 {
		t.Logf("%s: answers slower than %s, by the second they were asked in: %v", name, m.limit, m.slow)
	}
	if len(bad) > 0 {
		t.Errorf("%s: failed answers: %v", name, bad)
	}
}

// step does one request of a mix like a real day: half of it reads. from is when it should have been sent, so that waiting counts.
func (s *system) step(x *shop, m *meter, from time.Time) {
	who := x.turn.Add(1)
	do := func(what, role, method, path, key string, body any) (string, bool) {
		status, out := s.askAt(s.at[s.turn.Add(1)%int64(len(s.at))], x, role, who, method, path, key, body)
		m.add(sample{what, time.Since(from), status, out["code"]})
		id, _ := out["id"].(string)
		return id, status >= 200 && status < 300
	}
	create := func(body map[string]any, pool string) {
		body["currency"], body["reference"] = "NGN", reference()
		if id, ok := do("create", "maker", "POST", "/intents", testdb.Key(), body); ok {
			x.put(pool, id)
		}
	}
	switch n := rand.IntN(100); { // #nosec G404 -- only chooses what to ask
	case n < 4: // the same request twice at the same moment
		body, key := map[string]any{"kind": "payment", "amount_minor": payment, "currency": "NGN", "reference": reference()}, testdb.Key()
		var ids [2]string
		var both sync.WaitGroup
		for i := range ids {
			both.Add(1)
			go func() { defer both.Done(); ids[i], _ = do("create", "maker", "POST", "/intents", key, body) }()
		}
		both.Wait()
		if ids[0] != ids[1] || ids[0] == "" {
			s.t.Errorf("one key and two payments: %v", ids)
			return
		}
		x.put("unpaid", ids[0])
		return
	case n < 24:
		create(map[string]any{"kind": "payment", "amount_minor": payment}, "unpaid")
		return
	case n < 38:
		if id, ok := x.take("unpaid"); ok {
			if _, ok = do("confirm", "sandbox_operator", "POST", "/intents/"+id+"/simulate-confirm", "", nil); ok {
				x.put("paid", id)
			}
			return
		}
	case n < 43:
		if id, ok := x.take("paid"); ok {
			create(map[string]any{"kind": "refund", "amount_minor": 1000, "payment_id": id}, "waiting")
			return
		}
	case n < 46:
		create(map[string]any{"kind": "transfer", "amount_minor": 2000}, "waiting")
		return
	case n < 52:
		if id, ok := x.take("waiting"); ok {
			do("approve", "checker", "POST", "/intents/"+id+"/approve", "", map[string]string{"reason": "load test"})
			return
		}
	}
	path := []string{"/intents", "/balances", "/ledger/accounts", "/settlements"}[rand.IntN(4)] // #nosec G404
	do("read", "auditor", "GET", path, "", nil)
}

// run sends rate requests a second, whether or not the ones before were answered.
func (s *system) run(name string, rate int, long time.Duration, hot *shop, others []*shop) {
	s.t.Helper()
	m, start := &meter{limit: target}, time.Now()
	var all sync.WaitGroup
	stop := make(chan struct{})
	var waiting, connections, jobs int
	var lag float64
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			case <-time.After(500 * time.Millisecond):
			}
			var w, c int
			if e := s.admin.QueryRow(s.ctx, "select (select count(*) from pg_locks where not granted),(select count(*) from pg_stat_activity where datname=current_database())").Scan(&w, &c); e != nil {
				s.t.Error(e)
				return
			}
			n, l := s.work()
			waiting, connections, jobs, lag = max(waiting, w), max(connections, c), max(jobs, n), max(lag, l)
		}
	}()
	for i := range int(long.Seconds() * float64(rate)) {
		when := start.Add(time.Duration(i) * time.Second / time.Duration(rate))
		time.Sleep(time.Until(when))
		x := others[i%len(others)]
		if i%10 < 3 {
			x = hot // three of ten requests are for one shop
		}
		all.Add(1)
		go func() { defer all.Done(); s.step(x, m, when) }()
	}
	all.Wait()
	took := time.Since(start)
	close(stop)
	<-watched
	m.report(s.t, name, took)
	s.t.Logf("%s, database: at most %d connections and %d waits for a lock at once. Worker: at most %d jobs open, the oldest %.1f s late", name, connections, waiting, jobs, lag)
	if len(m.all) < int(long.Seconds())*rate*98/100 {
		s.t.Errorf("only %d requests were sent", len(m.all))
	}
	if lag > 30 {
		s.t.Errorf("%s: jobs waited up to %.0f s", name, lag)
	}
}

// TestLoad is the proposed pilot load, with bank statements coming in and one shop paying out all it has at the same time.
func TestLoad(t *testing.T) {
	s := newSystem(t)
	long := time.Minute
	if v := os.Getenv("LOAD_TIME"); v != "" {
		var e error
		if long, e = time.ParseDuration(v); e != nil {
			t.Fatal(e)
		}
	}
	hot := s.shop(10, funds)
	var others []*shop
	for range 12 {
		others = append(others, s.shop(4, funds))
	}
	// Shops whose money of ten days ago is compared with their bank statement while everybody else works.
	var compared sync.WaitGroup
	statements := &meter{limit: statement}
	const lines, uploads = 300, 6
	for i := range uploads {
		x := s.shop(1, funds)
		if e := store.Scoped(s.ctx, s.admin, x.ID, func(tx pgx.Tx) error {
			_, e := tx.Exec(s.ctx, `with n as (select gen_random_uuid() as id,i from generate_series(1,$2::int) i),
     made as (insert into cufs.intents(id,tenant_id,mode,kind,amount_minor,currency,reference,state,created_by,created_at,updated_at) select id,$1,'sandbox','payment',1000+i,'NGN','MANY-'||i,'sandbox_confirmed','fund',now()-interval '10 days',now()-interval '10 days' from n)
    insert into cufs.journal(tenant_id,mode,intent_id,debit_account,credit_account,amount_minor,currency,evidence_type,created_at) select $1,'sandbox',n.id,d.id,c.id,1000+n.i,'NGN','sandbox_simulation',now()-interval '10 days'
     from n,cufs.ledger_accounts d,cufs.ledger_accounts c where d.tenant_id=$1 and c.tenant_id=$1 and d.code='SIM_CLEARING' and c.code='SIM_MERCHANT_PAYABLE'`, x.ID, lines-1)
			return e
		}); e != nil {
			t.Fatal(e)
		}
		compared.Add(1)
		go func() {
			defer compared.Done()
			time.Sleep(long * time.Duration(i) / uploads)
			_, sample300 := s.ask(x, "sandbox_operator", "GET", "/bank-statements/sample", "", nil)
			from := time.Now()
			status, out := s.ask(x, "sandbox_operator", "POST", "/bank-statements", testdb.Key(), sample300)
			statements.add(sample{"bank statement", time.Since(from), status, out["code"]})
			if out["matched"] != float64(lines) {
				t.Errorf("bank statement: %v", out)
			}
		}()
	}
	s.run("sustained", sustained, long, hot, others)
	compared.Wait()
	statements.report(t, fmt.Sprintf("statements of %d lines", lines), long)

	// Money for 50 payouts, and 150 people who want one at the same moment as the burst.
	const enough, asked, each = 50, 150, 2000
	poor := s.shop(10, enough*each)
	var given, refused, busy atomic.Int64
	var asking sync.WaitGroup
	for range asked {
		asking.Add(1)
		go func() {
			defer asking.Done()
			who, key, body := poor.turn.Add(1), testdb.Key(), map[string]any{"kind": "transfer", "amount_minor": each, "currency": "NGN", "reference": reference()}
			again := func() (int, map[string]any) {
				return s.askAt(s.at[s.turn.Add(1)%int64(len(s.at))], poor, "maker", who, "POST", "/intents", key, body)
			}
			status, out := again()
			for from := time.Now(); status == 503 && time.Since(from) < time.Minute; status, out = again() { // too many at once: sent again with the same key
				busy.Add(1)
				time.Sleep(time.Second)
			}
			switch {
			case status == 201:
				given.Add(1)
				poor.put("waiting", out["id"].(string))
			case status == 409 && out["code"] == "not_enough_available":
				refused.Add(1)
			default:
				t.Errorf("payout: %d %v", status, out)
			}
		}()
	}
	s.run("burst", burst, 15*time.Second, hot, others)
	asking.Wait()
	if given.Load() != enough || refused.Load() != asked-enough {
		t.Errorf("money for %d payouts: %d were taken on and %d refused", enough, given.Load(), refused.Load())
	}
	t.Logf("%d payouts at once: %d taken on, %d refused for lack of money, %d times told to try again", asked, given.Load(), refused.Load(), busy.Load())
	for id, ok := poor.take("waiting"); ok; id, ok = poor.take("waiting") {
		if status, out := s.ask(poor, "checker", "POST", "/intents/"+id+"/approve", "", map[string]string{"reason": "load test"}); status != 200 {
			t.Fatal(status, out)
		}
	}
	t.Logf("the worker finished everything %.1f s after the last request", s.drained(2*time.Minute).Seconds())
	for _, x := range append(others, hot, poor) {
		s.books(x)
	}
	if _, out := s.ask(poor, "auditor", "GET", "/balances", "", nil); fmt.Sprint(out["simulated_payable_minor"]) != "0" {
		t.Errorf("the shop that paid out everything still has %v", out["simulated_payable_minor"])
	}
}
