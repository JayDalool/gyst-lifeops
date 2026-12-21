package services

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services/jobpermit"
)

// Test support for the GYST-200 job engine. Fictional data only: job kinds
// "probe.*", effect keys "probe:<n>:<m>", a loopback provider that counts
// requests by client key.

// jobsProvider is a loopback provider counting POSTs per client key.
type jobsProvider struct {
	mu    sync.Mutex
	n     map[string]int
	delay func() time.Duration
	srv   *httptest.Server
	// status for the next request, 0 = 201
	status atomic.Int32
}

func newJobsProvider(t *testing.T, delay func() time.Duration) *jobsProvider {
	t.Helper()
	p := &jobsProvider{n: map[string]int{}, delay: delay}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		p.mu.Lock()
		p.n[r.URL.Query().Get("k")]++
		p.mu.Unlock()
		if p.delay != nil {
			time.Sleep(p.delay())
		}
		if s := p.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		w.WriteHeader(201)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *jobsProvider) counts() (keys, doubled int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range p.n {
		keys++
		if n > 1 {
			doubled++
		}
	}
	return
}

func (p *jobsProvider) total() (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.n {
		n += c
	}
	return
}

// fakeAdapter is the test provider's adapter. It follows the Permit rule:
// Use is the last call before the request. The hook lets a test pause or kill
// the process there ("before_send").
type fakeAdapter struct {
	name   string
	url    string
	point  func(string)
	query  func(repository.Effect) (QueryAnswer, error)
	client *http.Client
}

func (a *fakeAdapter) Name() string {
	if a.name == "" {
		return "fake"
	}
	return a.name
}

func (a *fakeAdapter) Send(ctx context.Context, p *jobpermit.Permit, e repository.Effect) SendResult {
	if err := p.Use(); err != nil {
		return UnknownResult("late")
	}
	if a.point != nil {
		a.point("before_send")
	}
	c := a.client
	if c == nil {
		c = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url+"/send?k="+e.Client, strings.NewReader("x"))
	if err != nil {
		return UnknownResult("request")
	}
	resp, err := c.Do(req)
	if err != nil {
		return UnknownResult("timeout")
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return SentOK()
	default:
		return UnknownResult("status") // 3xx, 4xx and 5xx are all unknown (ruling)
	}
}

// CanQuery is false when the fake has no query function, like an adapter whose
// provider cannot be asked.
func (a *fakeAdapter) CanQuery() bool { return a.query != nil }

func (a *fakeAdapter) Query(ctx context.Context, e repository.Effect) (QueryAnswer, error) {
	if a.query == nil {
		return 0, ErrNoQuery
	}
	return a.query(e)
}

// jobsEnv is a migrated database with the repository and a started mark.
type jobsEnv struct {
	DB   *sql.DB
	Path string
	Dir  string
	Repo *repository.Repository
	Mark *Mark
	Gate SendsGate
}

func newJobsEnv(t *testing.T) *jobsEnv {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "lifeops.db")
	d := migratedDBAt(t, path)
	t.Cleanup(func() { d.Close() })
	d.Exec(`CREATE TABLE probe_runs (job_id INTEGER NOT NULL)`)
	env := &jobsEnv{DB: d, Path: path, Dir: dir, Repo: repository.New(d), Mark: NewMark(dir)}
	g, err := StartCheck(context.Background(), env.Repo, env.Mark, time.Unix(1796020000, 0), true)
	if err != nil || !g.Open {
		t.Fatalf("first start: %+v %v", g, err)
	}
	env.Gate = g
	return env
}

func n1(d *sql.DB, q string, args ...any) (n int) {
	d.QueryRow(q, args...).Scan(&n)
	return
}

// probeKinds registers the two probe kinds on e: an effect kind and a DB-only
// kind that records its own run in probe_runs.
func probeKinds(t *testing.T, e *JobEngine, maxRun time.Duration) {
	t.Helper()
	for _, k := range []JobKind{
		{Name: "probe.effect", Lane: repository.LaneNormal, Class: repository.ClassEffect, MaxRun: maxRun, Adapter: "fake"},
		{Name: "probe.crit", Lane: repository.LaneCritical, Class: repository.ClassEffect, MaxRun: maxRun, Adapter: "fake"},
		{Name: "probe.internal", Lane: repository.LaneNormal, Class: repository.ClassInternal, MaxRun: maxRun,
			Tx: func(ctx context.Context, conn *sql.Conn, j *repository.Job) error {
				_, err := conn.ExecContext(ctx, `INSERT INTO probe_runs (job_id) VALUES (?)`, j.ID)
				return err
			}},
	} {
		if err := e.Register(k); err != nil {
			t.Fatal(err)
		}
	}
}

func addProbeJob(t *testing.T, repo *repository.Repository, i int, kind, lane, class string, effects int, due, expires time.Time) int64 {
	t.Helper()
	spec := repository.JobSpec{Kind: kind, Lane: lane, Class: class, DedupeKey: fmt.Sprintf("probe:%d", i), Origin: "service", Due: due, Now: due}
	if class == repository.ClassEffect {
		spec.Expires = expires
		for k := 1; k <= effects; k++ {
			spec.Effects = append(spec.Effects, repository.EffectSpec{Key: fmt.Sprintf("probe:%d:%d", i, k), Adapter: "fake", ClientKey: token()})
		}
	}
	id, _, err := repo.EnqueueJob(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// ---- child process (crash and pause tests) ----

// A child is this test binary re-run with GYST_JOBS_CHILD=1. It starts like
// the server would (start check, then claim and run until idle), and can be
// told to die or stop at a named point.

var (
	childKillN  atomic.Int64
	childPauseN atomic.Int64
)

func childPoint(name string) {
	if name == os.Getenv("JOBS_PAUSE") && childPauseN.Add(1) == 1 {
		// Stop this very thread: kill(getpid) is delivered to the process leader, and this
		// thread kept running for a moment (it read the old clock file and a send went
		// out after the test moved the clock). tgkill stops it on return from the call.
		runtime.LockOSThread()
		syscall.Tgkill(os.Getpid(), syscall.Gettid(), syscall.SIGSTOP)
		runtime.UnlockOSThread()
	}
	if name == os.Getenv("JOBS_KILL") && childKillN.Add(-1) == 0 {
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
}

func childClock() func() time.Time {
	f := os.Getenv("JOBS_CLOCK")
	return func() time.Time {
		if f == "" {
			return time.Now()
		}
		b, _ := os.ReadFile(f)
		n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		return time.Unix(0, n)
	}
}

func TestJobsChild(t *testing.T) {
	if os.Getenv("GYST_JOBS_CHILD") != "1" {
		t.Skip("child process only")
	}
	n, _ := strconv.Atoi(os.Getenv("JOBS_KILLN"))
	childKillN.Store(int64(n))
	path := os.Getenv("JOBS_DB")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	repo := repository.New(d)
	repo.SetJobsHook(childPoint)
	mark := NewMark(filepath.Dir(path))
	mark.Point = childPoint
	now := childClock()
	lease := 30 * time.Second
	if v := os.Getenv("JOBS_LEASE"); v != "" {
		lease, _ = time.ParseDuration(v)
	}
	e := NewJobEngine(repo, mark, now, lease)
	e.Point = childPoint
	e.RegisterAdapter(&fakeAdapter{url: os.Getenv("JOBS_URL"), point: childPoint})
	probeKinds(t, e, time.Minute)
	lane := repository.LaneNormal
	if os.Getenv("JOBS_AI") == "1" { // GYST-200 J2-2: the AI lane with a fake meter
		e.AllowAIKinds()
		e.RegisterAdapter(&aiAdapter{url: os.Getenv("JOBS_URL"), point: childPoint})
		if err := e.Register(aiKind(time.Minute)); err != nil {
			t.Fatal(err)
		}
		lane = repository.LaneAI
	}
	g, err := StartCheck(context.Background(), repo, mark, now(), false)
	fmt.Printf("START open=%v held=%v reason=%q err=%v\n", g.Open, g.Held, g.Reason, err)
	e.SetGate(g)
	workers, _ := strconv.Atoi(os.Getenv("JOBS_WORKERS"))
	var wg sync.WaitGroup
	for w := 0; w < max(workers, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idle := 0
			for idle < 4 {
				ran, err := e.ClaimAndRun(context.Background(), lane)
				if err != nil || !ran {
					idle++
					time.Sleep(30 * time.Millisecond)
					continue
				}
				idle = 0
			}
		}()
	}
	wg.Wait()
}

func spawnJobsChild(path, url, clockFile string, extra ...string) *exec.Cmd {
	c := exec.Command(os.Args[0], "-test.run=^TestJobsChild$", "-test.v")
	c.Env = append(os.Environ(), "GYST_JOBS_CHILD=1", "JOBS_DB="+path, "JOBS_URL="+url, "JOBS_CLOCK="+clockFile)
	// The race runtime sleeps 1 s at every normal exit (GORACE atexit_sleep_ms);
	// each child paid that. The parent keeps the default and any CI GORACE options.
	c.Env = append(c.Env, "GORACE="+strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	c.Env = append(c.Env, extra...)
	return c
}

func writeClock(t *testing.T, f string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(f, []byte(fmt.Sprint(at.UnixNano())), 0o600); err != nil {
		t.Fatal(err)
	}
}

// jobsReport checks the end rules over the whole database and fails when
// nothing ran at all: a crash test that exercised nothing proves nothing.
func jobsReport(t *testing.T, d *sql.DB, p *jobsProvider, label string) (doubled int) {
	t.Helper()
	sent, doubled := p.counts()
	if n1(d, `SELECT coalesce(sum(attempts),0) FROM jobs`) == 0 {
		t.Errorf("%s: VACUOUS, no job was ever claimed", label)
	}
	var s string
	d.QueryRow(`PRAGMA integrity_check`).Scan(&s)
	if bad := n1(d, `SELECT count(*) FROM pragma_foreign_key_check`); s != "ok" || bad != 0 {
		t.Errorf("%s: integrity %s fk %d", label, s, bad)
	}
	bad := n1(d, `SELECT count(*) FROM jobs j WHERE j.state IN ('done','failed','held','expired') AND EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id=j.id AND e.state IN ('planned','sending','unknown'))`)
	bad += n1(d, `SELECT count(*) FROM jobs j WHERE j.state='unknown' AND NOT EXISTS (SELECT 1 FROM job_effects e WHERE e.job_id=j.id AND e.state='unknown')`)
	if bad != 0 {
		t.Errorf("%s: %d jobs break the end rule", label, bad)
	}
	twice := n1(d, `SELECT count(*) FROM (SELECT job_id FROM probe_runs GROUP BY job_id HAVING count(*)>1)`)
	if twice != 0 {
		t.Errorf("%s: %d DB-only jobs ran twice", label, twice)
	}
	if doubled != 0 {
		t.Errorf("%s: %d client keys reached the provider more than once", label, doubled)
	}
	t.Logf("%s: provider keys=%d doubled=%d | effects sent=%d unknown=%d not_sent=%d open=%d | jobs done=%d unknown=%d failed=%d expired=%d held=%d open=%d | DB-only twice=%d never=%d",
		label, sent, doubled,
		n1(d, `SELECT count(*) FROM job_effects WHERE state='sent'`), n1(d, `SELECT count(*) FROM job_effects WHERE state='unknown'`),
		n1(d, `SELECT count(*) FROM job_effects WHERE state='not_sent'`), n1(d, `SELECT count(*) FROM job_effects WHERE state IN ('planned','sending')`),
		n1(d, `SELECT count(*) FROM jobs WHERE state='done'`), n1(d, `SELECT count(*) FROM jobs WHERE state='unknown'`),
		n1(d, `SELECT count(*) FROM jobs WHERE state='failed'`), n1(d, `SELECT count(*) FROM jobs WHERE state='expired'`),
		n1(d, `SELECT count(*) FROM jobs WHERE state='held'`), n1(d, `SELECT count(*) FROM jobs WHERE state IN ('ready','running')`),
		twice, n1(d, `SELECT count(*) FROM jobs WHERE class='internal' AND id NOT IN (SELECT job_id FROM probe_runs)`))
	return doubled
}
