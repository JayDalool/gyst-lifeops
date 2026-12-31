package services

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/repository"
)

// GYST-200 J2: the lanes (c1, c5). Real running lanes, injected ticks, a fake
// clock; the assertions are rows and provider counts, never a sleep.

type manualTicker struct {
	mu    sync.Mutex
	chans []chan time.Time
}

func (m *manualTicker) New() (<-chan time.Time, func()) {
	c := make(chan time.Time, 1)
	m.mu.Lock()
	m.chans = append(m.chans, c)
	m.mu.Unlock()
	return c, func() {}
}

func (m *manualTicker) Fire() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.chans {
		select {
		case c <- time.Time{}:
		default:
		}
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Set(t time.Time)     { c.mu.Lock(); c.t = t; c.mu.Unlock() }
func (c *fakeClock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// pollUntil is true when cond held within d of real time.
func pollUntil(d time.Duration, cond func() bool) bool {
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

func waitForJobs(t *testing.T, what string, cond func() bool) {
	t.Helper()
	// 60 s, not 10: under -race with the parallel tests the workers can be starved
	// for several seconds. The loop returns the moment cond holds, so passing runs stay fast.
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type laneFixture struct {
	*jobsEnv
	E     *JobEngine
	R     *JobRunner
	Clk   *fakeClock
	Tk    *manualTicker
	P     *jobsProvider
	block chan struct{}
	runs  atomic.Int32
}

func newLaneFixture(t *testing.T) *laneFixture {
	t.Helper()
	env := newJobsEnv(t)
	f := &laneFixture{jobsEnv: env, Clk: &fakeClock{t: time.Unix(1796020000, 0)}, Tk: &manualTicker{}, block: make(chan struct{})}
	f.P = newJobsProvider(t, nil)
	f.E = NewJobEngine(env.Repo, env.Mark, f.Clk.Now, 30*time.Second)
	f.E.RegisterAdapter(&fakeAdapter{url: f.P.srv.URL})
	f.E.AllowAIKinds()
	probeKinds(t, f.E, time.Minute)
	// DB-only kinds in every lane, and a blocked AI-lane kind that ignores its context
	for _, lane := range []string{repository.LaneCritical, repository.LaneNormal, repository.LaneAI} {
		lane := lane
		if err := f.E.Register(JobKind{Name: "lane." + lane, Lane: lane, Class: repository.ClassInternal, MaxRun: time.Minute,
			Tx: func(ctx context.Context, conn *sql.Conn, j *repository.Job) error {
				_, err := conn.ExecContext(ctx, `INSERT INTO probe_runs (job_id) VALUES (?)`, j.ID)
				return err
			}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.E.Register(JobKind{Name: "ai.blocked", Lane: repository.LaneAI, Class: repository.ClassRead, MaxRun: time.Minute,
		Run: func(ctx context.Context, j *repository.Job) error { f.runs.Add(1); <-f.block; return nil }}); err != nil {
		t.Fatal(err)
	}
	f.E.SetGate(env.Gate)
	f.R = NewJobRunner(f.E, f.Tk.New)
	t.Cleanup(func() { close(f.block); f.R.Close(2 * time.Second) })
	return f
}

func (f *laneFixture) enqueue(t *testing.T, i int, kind, lane, class string, due time.Time) int64 {
	t.Helper()
	id, _, err := f.Repo.EnqueueJob(context.Background(), repository.JobSpec{Kind: kind, Lane: lane, Class: class, DedupeKey: "lane:" + kind + ":" + time.Duration(i).String(), Origin: "service", Due: due, Now: due})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *laneFixture) state(id int64) string {
	var s string
	f.DB.QueryRow(`SELECT state FROM jobs WHERE id=?`, id).Scan(&s)
	return s
}

// c1: in every lane a job is claimed within 60 s of its time, once; the fake
// clock moves in 5 s ticks.
func TestJobLanesClaimWithin60s(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	f := newLaneFixture(t)
	t0 := f.Clk.Now()
	due := t0.Add(30 * time.Second)
	ids := map[string]int64{}
	for i, lane := range []string{repository.LaneCritical, repository.LaneNormal, repository.LaneAI} {
		ids[lane] = f.enqueue(t, i, "lane."+lane, lane, repository.ClassInternal, due)
	}
	f.R.Start(context.Background())
	for _, id := range ids {
		if f.state(id) != "ready" {
			t.Fatal("claimed before it was due")
		}
	}
	var claimedAt time.Duration
	for step := 1; step <= 12; step++ { // 5 s each, up to 60 s after t0+30
		f.Clk.Set(t0.Add(time.Duration(30+step*5) * time.Second))
		f.Tk.Fire()
		// real time for the workers to answer this fake tick (generous: -race is slow)
		all := pollUntil(1500*time.Millisecond, func() bool {
			for _, id := range ids {
				if f.state(id) != "done" {
					return false
				}
			}
			return true
		})
		if all {
			claimedAt = time.Duration(step*5) * time.Second
			break
		}
	}
	if claimedAt == 0 || claimedAt > 60*time.Second {
		t.Fatalf("jobs were not all claimed within 60 s of their time (claimedAt %v)", claimedAt)
	}
	if n := n1(f.DB, `SELECT count(*) FROM probe_runs`); n != 3 {
		t.Fatalf("runs %d, want 3 (once each)", n)
	}
}

// c1: after downtime the jobs that came due meanwhile are claimed within 60 s of the start, once.
func TestJobLanesAfterDowntime(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	due := f.Clk.Now().Add(-3 * time.Hour)
	var ids []int64
	for i, lane := range []string{repository.LaneCritical, repository.LaneNormal, repository.LaneAI} {
		ids = append(ids, f.enqueue(t, i, "lane."+lane, lane, repository.ClassInternal, due))
	}
	f.R.Start(context.Background())
	waitForJobs(t, "downtime jobs done", func() bool {
		for _, id := range ids {
			if f.state(id) != "done" {
				return false
			}
		}
		return true
	})
	if n := n1(f.DB, `SELECT count(*) FROM probe_runs`); n != 3 {
		t.Fatalf("runs %d, want 3", n)
	}
}

// c1: the clock set back, then far ahead: no double run and no stuck lease.
func TestJobClockSetBackAndAhead(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	t0 := f.Clk.Now()
	id := f.enqueue(t, 1, "lane.normal", repository.LaneNormal, repository.ClassInternal, t0)
	tok := token()
	j, _ := f.Repo.ClaimJob(context.Background(), t0, "normal", []string{"lane.normal"}, 30*time.Second, tok)
	if j == nil || j.ID != id {
		t.Fatal(j)
	}
	// clock jumps back an hour: the lease is more than two leases ahead, so it counts as lost
	j2, _ := f.Repo.ClaimJob(context.Background(), t0.Add(-time.Hour), "normal", []string{"lane.normal"}, 30*time.Second, token())
	if j2 == nil || j2.ID != id {
		t.Fatal("a lease from the future kept the job stuck")
	}
	// the first owner cannot finish it any more
	if err := f.Repo.CompleteJob(context.Background(), id, tok, t0, nil); err == nil {
		t.Fatal("the owner of a lost lease completed the job")
	}
	// clock far ahead: the second claim's lease has ended too; the job is claimable once more
	j3, _ := f.Repo.ClaimJob(context.Background(), t0.Add(240*time.Hour), "normal", []string{"lane.normal"}, 30*time.Second, token())
	if j3 == nil {
		t.Fatal("a lease from the past kept the job stuck")
	}
	if err := f.Repo.CompleteJob(context.Background(), id, j3.ClaimToken, t0.Add(240*time.Hour), func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO probe_runs (job_id) VALUES (?)`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n1(f.DB, `SELECT count(*) FROM probe_runs`) != 1 {
		t.Fatal("not exactly once")
	}
}

// c5: ten AI jobs are blocked (code that ignores its context) for five fake
// minutes. A critical effect job still goes out within 60 s of its time, on a
// lane of its own, while the normal lane also keeps working.
func TestJobCriticalLaneIgnoresBlockedAILane(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	t0 := f.Clk.Now()
	for i := 0; i < 10; i++ {
		f.enqueue(t, i, "ai.blocked", repository.LaneAI, repository.ClassRead, t0)
	}
	f.R.Start(context.Background())
	waitForJobs(t, "both AI workers blocked", func() bool { return f.runs.Load() == int32(LaneSizes[repository.LaneAI]) })
	// five fake minutes pass, ticking every 5 s
	for s := 5; s <= 300; s += 5 {
		f.Clk.Set(t0.Add(time.Duration(s) * time.Second))
		f.Tk.Fire()
	}
	due := f.Clk.Now()
	critical := addProbeJob(t, f.Repo, 500, "probe.crit", repository.LaneCritical, repository.ClassEffect, 1, due, due.Add(time.Hour))
	normal := f.enqueue(t, 501, "lane.normal", repository.LaneNormal, repository.ClassInternal, due)
	var sentAt time.Duration
	for s := 5; s <= 60; s += 5 {
		f.Clk.Set(due.Add(time.Duration(s) * time.Second))
		f.Tk.Fire()
		if pollUntil(1500*time.Millisecond, func() bool { return f.P.total() == 1 && f.state(critical) == "done" }) {
			sentAt = time.Duration(s) * time.Second
			break
		}
	}
	if sentAt == 0 {
		t.Fatalf("the critical effect did not go out within 60 s while the AI lane was blocked (requests %d)", f.P.total())
	}
	if f.state(normal) != "done" {
		t.Fatal("the normal lane stopped too")
	}
	if f.runs.Load() != int32(LaneSizes[repository.LaneAI]) {
		t.Fatalf("more AI jobs ran than workers: %d", f.runs.Load())
	}
}

// N11: a worker whose code ignores cancel is replaced once, counted; Close returns within the bound.
// Not parallel (GYST-329): asserts a wall-clock bound (time.Since), which parallel load would break.
func TestJobWorkerReplacedOnceAndCloseBounded(t *testing.T) {
	f := newLaneFixture(t)
	f.R.ReplaceAfter = 150 * time.Millisecond
	t0 := f.Clk.Now()
	for i := 0; i < 6; i++ {
		f.enqueue(t, i, "ai.blocked", repository.LaneAI, repository.ClassRead, t0)
	}
	f.R.Start(context.Background())
	waitForJobs(t, "workers replaced", func() bool { return f.R.Replaced.Load() >= int32(LaneSizes[repository.LaneAI]) })
	// a replacement claims the next job: more than 2 started
	waitForJobs(t, "replacements claim jobs", func() bool { return f.runs.Load() > int32(LaneSizes[repository.LaneAI]) })
	t0c := time.Now()
	f.R.Close(5 * time.Second)
	if time.Since(t0c) > 6*time.Second {
		t.Fatal("Close was not bounded")
	}
}

// A panic in a lane's job is a failure of that job and the worker goes on.
func TestJobPanicInLaneKeepsWorkerAlive(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	f.E.Register(JobKind{Name: "lane.panic", Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: time.Minute, Run: func(context.Context, *repository.Job) error { panic("value") }})
	t0 := f.Clk.Now()
	f.enqueue(t, 1, "lane.panic", repository.LaneNormal, repository.ClassRead, t0)
	ok := f.enqueue(t, 2, "lane.normal", repository.LaneNormal, repository.ClassInternal, t0)
	f.R.Start(context.Background())
	waitForJobs(t, "the job after the panic ran", func() bool { return f.state(ok) == "done" })
	var failures int
	f.DB.QueryRow(`SELECT failures FROM jobs WHERE kind='lane.panic'`).Scan(&failures)
	if failures != 1 {
		t.Fatalf("failures %d", failures)
	}
}

// GYST-200 runner fix: Close waited for no in-flight claim. A claim that is
// running when Close is called must finish before Close returns, so nothing
// writes after the database is closed and its folder removed.
func TestRunnerCloseWaitsForAnInFlightClaim(t *testing.T) {
	t.Parallel()
	f := newLaneFixture(t)
	var started, finished atomic.Bool
	if err := f.E.Register(JobKind{Name: "probe.slow", Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: time.Minute,
		Run: func(ctx context.Context, j *repository.Job) error { // ignores ctx on purpose
			started.Store(true)
			time.Sleep(400 * time.Millisecond)
			finished.Store(true)
			return nil
		}}); err != nil {
		t.Fatal(err)
	}
	f.enqueue(t, 1, "probe.slow", repository.LaneNormal, repository.ClassRead, f.Clk.Now())
	f.R.Start(context.Background())
	f.Tk.Fire()
	waitForJobs(t, "the slow claim started", started.Load)
	if !f.R.Close(5 * time.Second) {
		t.Fatal("Close gave up on a claim that finishes in 400 ms")
	}
	if !finished.Load() {
		t.Fatal("Close returned while a claim was still in flight")
	}
}

// A claim that never returns does not hang Close: it gives up at its bound.
// Not parallel (GYST-329): asserts a wall-clock bound (time.Since), which parallel load would break.
func TestRunnerCloseIsBoundedWhenAClaimIsStuck(t *testing.T) {
	f := newLaneFixture(t)
	f.enqueue(t, 1, "ai.blocked", repository.LaneAI, repository.ClassRead, f.Clk.Now())
	f.R.Start(context.Background())
	f.Tk.Fire()
	waitForJobs(t, "the stuck claim started", func() bool { return f.runs.Load() == 1 })
	t0 := time.Now()
	ok := f.R.Close(300 * time.Millisecond)
	if ok {
		t.Fatal("Close reported a stuck claim as ended")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("Close took %v with a 300 ms bound", d)
	}
}
