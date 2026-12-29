package services

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"lifeops-tracker/internal/repository"
)

// GYST-200 J1, c1 and c2: forced restarts. A child process (this test binary)
// is SIGKILLed at named points of the engine, the repository and the mark
// file; a later start recovers. Fake clock in a file so the lease can end
// without waiting. No client key may reach the provider twice, every job ends
// in a listed state, DB-only work runs exactly once.

var jobsKillPoints = []string{
	"before_claim", "in_claim_tx", "after_claim", "in_sending_tx", "after_sending",
	"mark_locked", "mark_synced", "mark_renamed", "after_mark_file", "before_send", "after_send",
	"in_settle_tx", "after_settle", "in_finish_tx", "in_internal_tx", "after_internal",
}

func TestJobsKillPoints(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	env := newJobsEnv(t)
	at := time.Unix(1796020000, 0)
	for i := 1; i <= 40; i++ {
		if i%2 == 0 {
			addProbeJob(t, env.Repo, i, "probe.internal", repository.LaneNormal, repository.ClassInternal, 0, at, at)
		} else {
			addProbeJob(t, env.Repo, i, "probe.effect", repository.LaneNormal, repository.ClassEffect, 2, at, at.Add(10*time.Hour))
		}
	}
	p := newJobsProvider(t, nil)
	cf := filepath.Join(env.Dir, "clock")
	writeClock(t, cf, at)
	kills, hit := 0, map[string]bool{}
	for _, n := range []int{1, 2} {
		for _, k := range jobsKillPoints {
			out, err := spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_KILL="+k, "JOBS_KILLN="+strconv.Itoa(n)).CombinedOutput()
			if err != nil && strings.Contains(err.Error(), "killed") {
				kills++
				hit[k] = true
			} else {
				t.Logf("not killed at %s/%d: %v %.200s", k, n, err, out)
			}
			at = at.Add(31 * time.Second)
			writeClock(t, cf, at)
		}
	}
	for i := 0; i < 4; i++ {
		spawnJobsChild(env.Path, p.srv.URL, cf).Run()
		at = at.Add(31 * time.Second)
		writeClock(t, cf, at)
	}
	if kills < 20 || len(hit) != len(jobsKillPoints) {
		t.Fatalf("not exercised: %d kills, %d of %d points: %v", kills, len(hit), len(jobsKillPoints), hit)
	}
	jobsReport(t, env.DB, p, fmt.Sprintf("kill points SIGKILLs=%d points hit=%d of %d", kills, len(hit), len(jobsKillPoints)))
	if got := n1(env.DB, `SELECT count(*) FROM jobs WHERE class='internal' AND state='done'`); got != 20 {
		t.Errorf("DB-only jobs done = %d, want 20 (exactly once each)", got)
	}
	if n1(env.DB, `SELECT count(*) FROM jobs WHERE state IN ('ready','running')`) != 0 {
		t.Errorf("a job is still open after the restarts")
	}
}

// Three processes of three workers, random kills and SIGSTOP past the lease,
// slow sends: still no key twice, DB-only exactly once.
func TestJobsTwoProcesses(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("long")
	}
	seed := time.Now().UnixNano()
	if s := os.Getenv("JOBS_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}
	t.Logf("seed %d (set JOBS_SEED to repeat)", seed)
	rng := rand.New(rand.NewSource(seed))
	var mu sync.Mutex
	r := func(n int) int { mu.Lock(); defer mu.Unlock(); return rng.Intn(n) }
	env := newJobsEnv(t)
	at := time.Now().Add(-time.Minute)
	// 120 jobs is the full-size gate (non-race job). Under -race the final drain runs
	// the jobs one after another (single write queue) and cost 24 s; the chaos only
	// ever touched 5-13 of them, so 40 keep the same coverage.
	jobsN := 120
	if raceBuild {
		jobsN = 40
	}
	for i := 1; i <= jobsN; i++ {
		if i%2 == 0 {
			addProbeJob(t, env.Repo, i, "probe.internal", repository.LaneNormal, repository.ClassInternal, 0, at, at)
		} else {
			addProbeJob(t, env.Repo, i, "probe.effect", repository.LaneNormal, repository.ClassEffect, 2, at, at.Add(10*time.Hour))
		}
	}
	p := newJobsProvider(t, func() time.Duration { return time.Duration(r(120)) * time.Millisecond })
	kills, stops := 0, 0
	// Under -race the window is 12 s (GYST-329): it is the longest pole of the parallel
	// group; the kills >= 20 floor below still has to hold. Plain job keeps 25 s.
	chaosWindow := 25 * time.Second
	if raceBuild {
		chaosWindow = 12 * time.Second
	}
	stop := time.Now().Add(chaosWindow)
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			enough := func() bool { mu.Lock(); defer mu.Unlock(); return kills >= 100 }
			for time.Now().Before(stop) && !enough() {
				c := spawnJobsChild(env.Path, p.srv.URL, "", "JOBS_LEASE=80ms", "JOBS_WORKERS=3")
				c.Start()
				time.Sleep(time.Duration(r(400)) * time.Millisecond)
				if r(3) == 0 {
					c.Process.Signal(syscall.SIGSTOP)
					time.Sleep(200 * time.Millisecond)
					c.Process.Signal(syscall.SIGCONT)
					time.Sleep(150 * time.Millisecond)
					mu.Lock()
					stops++
					mu.Unlock()
				}
				c.Process.Kill()
				c.Wait()
				mu.Lock()
				kills++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	t.Logf("chaos: %d of %d jobs claimed %d times", n1(env.DB, `SELECT count(*) FROM jobs WHERE attempts>0`), jobsN, n1(env.DB, `SELECT coalesce(sum(attempts),0) FROM jobs`))
	time.Sleep(300 * time.Millisecond)
	out, _ := spawnJobsChild(env.Path, p.srv.URL, "", "JOBS_LEASE=10s").CombinedOutput()
	t.Logf("last start: %.120s", strings.TrimSpace(string(out)))
	if kills < 20 {
		t.Fatalf("only %d kills", kills)
	}
	jobsReport(t, env.DB, p, fmt.Sprintf("3 processes x 3 workers kills=%d pauses=%d", kills, stops))
	// a lost-lease reclaim is not a reported failure (C6): no DB-only job may be failed
	if n := n1(env.DB, `SELECT count(*) FROM jobs WHERE class='internal' AND state='failed'`); n != 0 {
		t.Errorf("%d DB-only jobs ended failed", n)
	}
}

// waitStopped waits until the child is in state T (stopped at its pause point), up to
// 10 s, and fails loudly if it never is: a fixed sleep proved nothing about that.
// Linux only, like the SIGSTOP the pause points use.
func waitStopped(t *testing.T, c *exec.Cmd, pt string) {
	t.Helper()
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		if allThreadsStopped(c.Process.Pid) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("VACUOUS: child never paused at %s", pt)
}

// allThreadsStopped: every thread of the process is in state T. The leader alone
// can show T while the thread that raised the SIGSTOP has not stopped yet.
func allThreadsStopped(pid int) bool {
	dirs, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil || len(dirs) == 0 {
		return false
	}
	for _, d := range dirs {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%s/stat", pid, d.Name()))
		if err != nil {
			return false
		}
		// "tid (comm) S ...": the state is the first field after the last ')'
		i := strings.LastIndexByte(string(b), ')')
		if i < 0 || len(b) <= i+2 || b[i+2] != 'T' {
			return false
		}
	}
	return true
}

// waitExit gives a resumed child up to d to finish by itself; the caller kills it after.
func waitExit(c *exec.Cmd, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", c.Process.Pid)); err != nil ||
			func() bool {
				i := strings.LastIndexByte(string(b), ')')
				return i >= 0 && len(b) > i+2 && (b[i+2] == 'Z')
			}() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// N10/c2: a paused owner whose lease ended and whom a second owner replaced
// wakes up and must not send. Pause points include just after a renewal.
func TestJobsPausedOwner(t *testing.T) {
	t.Parallel()
	for _, cfg := range []struct{ pt, class string }{
		{"after_claim", "internal"}, {"after_claim", "effect"}, {"in_sending_tx", "effect"}, {"after_sending", "effect"},
		{"mark_locked", "effect"}, {"after_mark_file", "effect"}, {"before_send", "effect"}, {"after_send", "effect"}, {"after_settle", "effect"},
	} {
		env := newJobsEnv(t)
		at := time.Unix(1796020000, 0)
		kind, class, eff := "probe.effect", repository.ClassEffect, 1
		if cfg.class == "internal" {
			kind, class, eff = "probe.internal", repository.ClassInternal, 0
		}
		addProbeJob(t, env.Repo, 1, kind, repository.LaneNormal, class, eff, at, at.Add(10*time.Hour))
		p := newJobsProvider(t, nil)
		cf := filepath.Join(env.Dir, "clock")
		writeClock(t, cf, at)
		a := spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_PAUSE="+cfg.pt)
		a.Start()
		waitStopped(t, a, cfg.pt)
		at = at.Add(31 * time.Second)
		writeClock(t, cf, at)
		b := spawnJobsChild(env.Path, p.srv.URL, cf)
		b.Start()
		bdone := make(chan struct{})
		go func() { b.Wait(); close(bdone) }()
		select {
		case <-bdone:
		case <-time.After(2 * time.Second): // paused while holding the write lock or the flock
		}
		a.Process.Signal(syscall.SIGCONT)
		waitExit(a, 5*time.Second)
		select {
		case <-bdone:
		case <-time.After(15 * time.Second):
			b.Process.Kill()
		}
		a.Process.Kill()
		a.Wait()
		at = at.Add(31 * time.Second)
		writeClock(t, cf, at)
		spawnJobsChild(env.Path, p.srv.URL, cf).Run()
		jobsReport(t, env.DB, p, fmt.Sprintf("paused at %s %s", cfg.pt, cfg.class))
	}
}

// N10: stopped after the mark, resumed past expires_at while the lease is
// still live and nobody else owns the job: Permit.Use refuses and nothing is sent.
func TestJobsPauseOverExpiry(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	at := time.Unix(1796020000, 0)
	addProbeJob(t, env.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, at, at.Add(20*time.Second))
	p := newJobsProvider(t, nil)
	cf := filepath.Join(env.Dir, "clock")
	writeClock(t, cf, at)
	a := spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_PAUSE=after_mark_file", "JOBS_LEASE=10m")
	a.Start()
	waitStopped(t, a, "after_mark_file")
	at = at.Add(25 * time.Second)
	writeClock(t, cf, at)
	a.Process.Signal(syscall.SIGCONT)
	waitExit(a, 5*time.Second)
	a.Process.Kill()
	a.Wait()
	jobsReport(t, env.DB, p, "stopped after the mark, resumed past expiry")
	if p.total() != 0 {
		t.Errorf("a send went out %d times after expiry", p.total())
	}
	if n1(env.DB, `SELECT count(*) FROM job_effects WHERE state='unknown' AND code='late'`) != 1 {
		t.Errorf("the late effect is not unknown 'late'")
	}
}

// N6: killed in the send window; then the expiry passes and more starts
// follow; then a crash loop. Unknown beats expired, failed and the try limit.
func TestJobsEndRules(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	at := time.Unix(1796020000, 0)
	addProbeJob(t, env.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 2, at, at.Add(40*time.Second))
	p := newJobsProvider(t, nil)
	cf := filepath.Join(env.Dir, "clock")
	writeClock(t, cf, at)
	spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_KILL=before_send", "JOBS_KILLN=1").Run()
	for i := 0; i < 7; i++ {
		at = at.Add(50 * time.Second)
		writeClock(t, cf, at)
		spawnJobsChild(env.Path, p.srv.URL, cf).Run()
	}
	jobsReport(t, env.DB, p, "crash in the send window, then expiry")
	var st string
	env.DB.QueryRow(`SELECT state FROM jobs WHERE id=1`).Scan(&st)
	if st != "unknown" {
		t.Errorf("job is %s, want unknown (an effect in doubt beats expiry)", st)
	}
	if n1(env.DB, `SELECT count(*) FROM job_effects WHERE state='not_sent' AND code='cancelled'`) != 1 {
		t.Errorf("planned sibling not cancelled")
	}

	env2 := newJobsEnv(t)
	at = time.Unix(1796020000, 0)
	addProbeJob(t, env2.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 2, at, at.Add(10*time.Hour))
	cf2 := filepath.Join(env2.Dir, "clock")
	for i := 0; i < 9; i++ {
		writeClock(t, cf2, at)
		k := "JOBS_KILL=after_claim"
		if i == 0 {
			k = "JOBS_KILL=before_send"
		}
		spawnJobsChild(env2.Path, p.srv.URL, cf2, k, "JOBS_KILLN=1").Run()
		at = at.Add(31 * time.Second)
	}
	jobsReport(t, env2.DB, p, "crash in the send window, then a crash loop")
	env2.DB.QueryRow(`SELECT state FROM jobs WHERE id=1`).Scan(&st)
	if st != "unknown" {
		t.Errorf("crash loop: job is %s, want unknown (not failed by the try limit)", st)
	}
}

// N8: a binary that does not know the kind claims nothing but still ends dead
// jobs by the generic recovery.
func TestJobsUnknownKindBinary(t *testing.T) {
	t.Parallel()
	env := newJobsEnv(t)
	at := time.Unix(1796020000, 0)
	addProbeJob(t, env.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, at, at.Add(100*time.Second))
	addProbeJob(t, env.Repo, 2, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, at, at.Add(100*time.Second))
	p := newJobsProvider(t, nil)
	cf := filepath.Join(env.Dir, "clock")
	writeClock(t, cf, at)
	spawnJobsChild(env.Path, p.srv.URL, cf, "JOBS_KILL=before_send", "JOBS_KILLN=1").Run()
	at = at.Add(31 * time.Second)
	writeClock(t, cf, at)
	// an older binary: it registers a different kind only
	e := NewJobEngine(env.Repo, env.Mark, func() time.Time { return at }, 30*time.Second)
	if err := e.Register(JobKind{Name: "other.kind", Lane: repository.LaneNormal, Class: repository.ClassInternal, MaxRun: time.Minute, Tx: nil}); err == nil {
		t.Fatal("internal kind without Tx must be refused")
	}
	noop := func(context.Context, *sql.Conn, *repository.Job) error { return nil }
	if err := e.Register(JobKind{Name: "other.kind", Lane: repository.LaneNormal, Class: repository.ClassInternal, MaxRun: time.Minute, Tx: noop}); err != nil {
		t.Fatal(err)
	}
	e.SetGate(env.Gate)
	if ran, err := e.ClaimAndRun(t.Context(), repository.LaneNormal); err != nil || ran {
		t.Fatalf("an older binary claimed a job it does not know: ran=%v err=%v", ran, err)
	}
	if n1(env.DB, `SELECT count(*) FROM job_effects WHERE job_id=1 AND state='unknown'`) != 1 || n1(env.DB, `SELECT attempts FROM jobs WHERE id=2`) != 0 {
		t.Errorf("older binary: recovery did not make the sending row unknown, or counted an attempt for job 2")
	}
	at = at.Add(120 * time.Second)
	if ran, _ := e.ClaimAndRun(t.Context(), repository.LaneNormal); ran {
		t.Fatal("claimed")
	}
	var s1, s2 string
	env.DB.QueryRow(`SELECT state FROM jobs WHERE id=1`).Scan(&s1)
	env.DB.QueryRow(`SELECT state FROM jobs WHERE id=2`).Scan(&s2)
	if s1 != "unknown" || s2 != "expired" {
		t.Errorf("past expiry: job1=%s (want unknown) job2=%s (want expired)", s1, s2)
	}
	spawnJobsChild(env.Path, p.srv.URL, cf).Run()
	jobsReport(t, env.DB, p, "forward again")
}
