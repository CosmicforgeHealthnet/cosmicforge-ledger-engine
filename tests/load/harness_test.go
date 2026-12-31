// Package load runs the real API and worker programs under load and with failures, on the disposable test database.
// It never talks to anything outside this computer. Run with `make test-load`; docs/LOAD.md explains the results.
package load

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// line stands between a program and the database or Redis, so that the connection can break or become slow.
type line struct {
	at    string
	down  atomic.Bool
	delay atomic.Int64 // milliseconds for every piece of data
	mu    sync.Mutex
	open  map[net.Conn]bool
}

func newLine(t *testing.T, to string) *line {
	t.Helper()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = l.Close() })
	x := &line{at: l.Addr().String(), open: map[net.Conn]bool{}}
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go x.carry(c, to)
		}
	}()
	return x
}
func (x *line) carry(c net.Conn, to string) {
	defer c.Close()
	if x.down.Load() {
		return
	}
	d, e := net.DialTimeout("tcp", to, 3*time.Second)
	if e != nil {
		return
	}
	defer d.Close()
	x.mu.Lock()
	x.open[c] = true
	x.mu.Unlock()
	defer func() { x.mu.Lock(); delete(x.open, c); x.mu.Unlock() }()
	done := make(chan struct{}, 2)
	pipe := func(from, into net.Conn) {
		b := make([]byte, 32<<10)
		for {
			n, e := from.Read(b)
			if n > 0 {
				time.Sleep(time.Duration(x.delay.Load()) * time.Millisecond)
				if _, e := into.Write(b[:n]); e != nil {
					break
				}
			}
			if e != nil {
				break
			}
		}
		done <- struct{}{}
	}
	go pipe(c, d)
	go pipe(d, c)
	<-done
}

// cut ends every connection and refuses new ones until heal.
func (x *line) cut() {
	x.down.Store(true)
	x.mu.Lock()
	defer x.mu.Unlock()
	for c := range x.open {
		_ = c.Close()
	}
}
func (x *line) heal() { x.down.Store(false) }

// through is a connection address that leads over the line.
func through(t *testing.T, address string, x *line) string {
	t.Helper()
	u, e := url.Parse(address)
	if e != nil {
		t.Fatal(e)
	}
	u.Host = x.at
	return u.String()
}
func hostOf(t *testing.T, address string) string {
	t.Helper()
	u, e := url.Parse(address)
	if e != nil {
		t.Fatal(e)
	}
	return u.Host
}

// program is one running API or worker.
type program struct {
	t    *testing.T
	path string
	env  []string
	db   *line
	mu   sync.Mutex
	cmd  *exec.Cmd
	end  chan struct{}
	log  *bytes.Buffer
}

func (p *program) start() {
	p.t.Helper()
	c := exec.Command(p.path) // #nosec G204 -- built by this test
	c.Env, c.Stdout, c.Stderr = p.env, p.log, p.log
	if e := c.Start(); e != nil {
		p.t.Fatal(e)
	}
	end := make(chan struct{})
	go func() { _ = c.Wait(); close(end) }()
	p.mu.Lock()
	p.cmd, p.end = c, end
	p.mu.Unlock()
}

// kill gives the program no chance to finish anything, as when a server loses power.
func (p *program) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.cmd.Process.Kill()
	<-p.end
}
func (p *program) alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.end:
		return false
	default:
		return true
	}
}

type system struct {
	t       *testing.T
	ctx     context.Context
	admin   *pgxpool.Pool
	apis    []*program
	at      []string
	worker  *program
	redis   *line
	client  *http.Client
	started time.Time
	turn    atomic.Int64
}

func freePort(t *testing.T) string {
	t.Helper()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	return l.Addr().String()
}

// newSystem starts two APIs and one worker, as a release does, with the settings and database rights that they really have.
func newSystem(t *testing.T) *system {
	t.Helper()
	if os.Getenv("LOAD_TEST") != "true" {
		t.Skip("LOAD_TEST is not true; run make test-load")
	}
	dir := t.TempDir()
	if out, e := exec.Command("go", "build", "-o", dir+string(filepath.Separator), "../../cmd/api", "../../cmd/worker").CombinedOutput(); e != nil {
		t.Fatalf("%v\n%s", e, out)
	}
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(inbox.Close)
	s := &system{t: t, ctx: context.Background(), admin: testdb.Migrator(t), started: time.Now(),
		client: &http.Client{Timeout: 25 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 200}}}
	redis := testdb.Env(t, "TEST_REDIS_URL")
	s.redis = newLine(t, hostOf(t, redis))
	make := func(name, database, listen string) *program {
		db := newLine(t, hostOf(t, database))
		p := &program{t: t, path: filepath.Join(dir, name), db: db, log: &bytes.Buffer{}, env: append(os.Environ(),
			"APP_ENV=local", "LOCAL_AUTH=true", "ENABLE_LIVE_PAYMENTS=false", "DATABASE_URL="+through(t, database, db), "REDIS_URL="+through(t, redis, s.redis),
			"HTTP_ADDR="+listen, "METRICS_ADDR="+freePort(t), "CORS_ORIGIN=http://localhost:4200", "SECOND_STEP_KEY=a key that is only for the tests",
			"EMAIL_FROM=pay@example.test", "LOCAL_MAIL_URL="+inbox.URL)}
		p.start()
		t.Cleanup(p.kill)
		return p
	}
	for range 2 {
		at := freePort(t)
		s.apis, s.at = append(s.apis, make("api", testdb.Env(t, "TEST_API_URL"), at)), append(s.at, at)
	}
	s.worker = make("worker", testdb.Env(t, "TEST_WORKER_URL"), freePort(t))
	for i := range s.at {
		s.until(15*time.Second, "the API is ready", func() bool {
			r, e := s.client.Get("http://" + s.at[i] + "/health/ready")
			if e != nil {
				return false
			}
			defer r.Body.Close()
			return r.StatusCode == 200
		})
	}
	return s
}
func (s *system) until(limit time.Duration, what string, ok func() bool) time.Duration {
	s.t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > limit {
			s.t.Fatalf("after %s still not true: %s\nAPI: %s\nworker: %s", limit, what, tail(s.apis[0].log), tail(s.worker.log))
		}
		time.Sleep(100 * time.Millisecond)
	}
	return time.Since(start)
}
func tail(b *bytes.Buffer) string {
	s := b.String()
	return s[max(0, len(s)-1500):]
}

// shop is a merchant with several people in each role, because one person may only ask 300 times a minute.
type shop struct {
	testdb.Tenant
	people map[string][]string // tokens of each role
	turn   atomic.Int64
	mu     sync.Mutex
	pools  map[string][]string // IDs that wait for their next step
}

func (s *system) shop(people int, funds int64) *shop {
	s.t.Helper()
	x := &shop{Tenant: testdb.NewTenant(s.t, s.admin), people: map[string][]string{}, pools: map[string][]string{}}
	for _, role := range []string{"maker", "checker", "sandbox_operator", "auditor"} {
		for i := range people {
			token, who := "cf_local_"+testdb.Key()+testdb.Key(), fmt.Sprintf("%s-%d", role, i)
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{"insert into cufs.memberships(tenant_id,issuer,subject,role) values($1,'local',$2,$3)", []any{x.ID, who, role}},
				{"insert into cufs.local_tokens(token_hash,tenant_id,subject,expires_at) values($1,$2,$3,now()+interval '1 hour')", []any{testdb.Hash(token), x.ID, who}},
			} {
				if _, e := s.admin.Exec(s.ctx, q.sql, q.args...); e != nil {
					s.t.Fatal(e)
				}
			}
			x.people[role] = append(x.people[role], token)
		}
	}
	if funds > 0 {
		testdb.Fund(s.t, s.admin, x.ID, funds)
	}
	return x
}
func (x *shop) put(pool, id string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.pools[pool] = append(x.pools[pool], id)
}
func (x *shop) take(pool string) (string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pools[pool]
	if len(p) == 0 {
		return "", false
	}
	x.pools[pool] = p[1:]
	return p[0], true
}

// ask sends one request to one of the APIs. The status is 0 when no answer came.
func (s *system) ask(x *shop, role, method, path, key string, body any) (int, map[string]any) {
	n := s.turn.Add(1)
	return s.askAt(s.at[n%int64(len(s.at))], x, role, x.turn.Add(1), method, path, key, body)
}

// askAt sends it to one API, as one person of that role: a key belongs to the person who used it.
func (s *system) askAt(at string, x *shop, role string, who int64, method, path, key string, body any) (int, map[string]any) {
	var b io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		b = bytes.NewReader(raw)
	}
	r, e := http.NewRequestWithContext(s.ctx, method, "http://"+at+"/v1/merchants/"+x.ID+path, b)
	if e != nil {
		return 0, nil
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	p := x.people[role]
	r.Header.Set("Authorization", "Bearer "+p[who%int64(len(p))])
	a, e := s.client.Do(r)
	if e != nil {
		return 0, nil
	}
	defer a.Body.Close()
	out := map[string]any{}
	if e = json.NewDecoder(a.Body).Decode(&out); e != nil {
		return 0, nil
	}
	return a.StatusCode, out
}

func (s *system) number(x *shop, sql string, args ...any) (n int64) {
	s.t.Helper()
	if e := store.Scoped(s.ctx, s.admin, x.ID, func(tx pgx.Tx) error { return tx.QueryRow(s.ctx, sql, args...).Scan(&n) }); e != nil {
		s.t.Fatal(e)
	}
	return n
}

// work is how many jobs wait or run, and how long the oldest one has been due.
func (s *system) work() (open int, oldest float64) {
	s.t.Helper()
	if e := s.admin.QueryRow(s.ctx, `select count(*),coalesce(extract(epoch from max(now()-scheduled_at) filter (where state='available')),0)::float8 from river_job
 where state in ('available','running') or (state in ('scheduled','retryable') and scheduled_at<now()+interval '3 minutes')`).Scan(&open, &oldest); e != nil {
		s.t.Fatal(e)
	}
	return
}

// drained waits until the worker has done everything.
func (s *system) drained(limit time.Duration) time.Duration {
	s.t.Helper()
	return s.until(limit, "the worker finished everything", func() bool { n, _ := s.work(); return n == 0 })
}

// books checks what must hold whatever happened: the ledger adds up, everything was booked exactly once, and nothing that
// somebody was told about is missing.
func (s *system) books(x *shop) {
	s.t.Helper()
	status, out := s.ask(x, "auditor", "GET", "/ledger/accounts", "", nil)
	if status != 200 {
		s.t.Fatal(status, out)
	}
	number := func(v any) (n int64) { _, _ = fmt.Sscan(fmt.Sprint(v), &n); return }
	var debits, credits int64
	for _, a := range out["items"].([]any) {
		m := a.(map[string]any)
		debits, credits = debits+number(m["debits_minor"]), credits+number(m["credits_minor"])
	}
	if debits != credits {
		s.t.Errorf("shop %s: debits %d, credits %d", x.ID, debits, credits)
	}
	paid := s.number(x, "select coalesce(sum(amount_minor-coalesce(fee_minor,0)),0) from cufs.intents where kind='payment' and state='sandbox_confirmed'")
	gone := s.number(x, "select coalesce(sum(amount_minor),0) from cufs.intents where kind in ('refund','transfer') and state='succeeded'")
	if status, out = s.ask(x, "auditor", "GET", "/balances", "", nil); status != 200 {
		s.t.Fatal(status, out)
	}
	if got := number(out["simulated_payable_minor"]); got != paid-gone {
		s.t.Errorf("shop %s: the balance is %d, but %d came in and %d left", x.ID, got, paid, gone)
	}
	if n := s.number(x, "select count(*)-count(distinct reference) from cufs.intents"); n != 0 {
		s.t.Errorf("shop %s: %d requests were made twice", x.ID, n)
	}
	if n := s.number(x, "select count(*) from cufs.intents where state in ('approved','processing')"); n != 0 {
		s.t.Errorf("shop %s: %d approved requests were never finished", x.ID, n)
	}
}

func reference() string { return "LOAD-" + strings.ToUpper(testdb.Key()) }
