package services

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
)

// GYST-200 code review items 2, 4 and 5.

// Item 2: an unknown send is asked about at 1 minute, not at the next
// six-hour slot. The slot job and its steps are already done and the clock is
// one minute past the send; a tick must make the query job.
func TestJobUnknownRecheckRunsOnTheTickNotTheSlot(t *testing.T) {
	// GYST-329: self-contained (own DB and dirs); parallel so the wait-bound job tests overlap and the -race run fits CI's budget.
	t.Parallel()
	f, loc, _ := newSlotFixture(t)
	f.P.status.Store(500)
	f.E.RegisterAdapter(&fakeAdapter{url: f.P.srv.URL, query: func(repository.Effect) (QueryAnswer, error) { return QueryFound, nil }})
	f.Clk.Set(time.Date(2026, 12, 1, 7, 0, 0, 0, loc))
	f.R.Start(context.Background())
	waitForJobs(t, "slot and steps done", func() bool {
		f.Tk.Fire()
		return n1(f.DB, `SELECT count(*) FROM jobs WHERE kind IN ('recon.six_hour','recon.effects','recon.training','recon.freshness') AND state='done'`) == 4
	})
	id := addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.Clk.Now(), f.Clk.Now().Add(10*time.Hour))
	waitForJobs(t, "the send went out and ended unknown", func() bool {
		f.Tk.Fire()
		return effectStateOf(f.DB, id) == "unknown"
	})
	f.Clk.Add(30 * time.Second)
	for i := 0; i < 20; i++ { // not due yet: no recheck job
		f.Tk.Fire()
		time.Sleep(5 * time.Millisecond)
	}
	if n := n1(f.DB, `SELECT count(*) FROM jobs WHERE dedupe_key LIKE 'recon.effects.recheck:%'`); n != 0 {
		t.Fatalf("%d recheck jobs before the 1 minute mark", n)
	}
	f.Clk.Add(40 * time.Second)
	waitForJobs(t, "the 1 minute check resolved the effect", func() bool {
		f.Tk.Fire()
		return effectStateOf(f.DB, id) == "sent"
	})
	if n1(f.DB, `SELECT count(*) FROM jobs WHERE dedupe_key LIKE 'recon.effects.recheck:%'`) == 0 {
		t.Fatal("the answer did not come from a recheck job")
	}
	if f.P.total() != 1 {
		t.Fatalf("%d requests, want 1", f.P.total())
	}
}

// Item 5: a panic that is caught in the scheduler or in a worker does not end
// it. The scheduler panics once, then the six-hour job still runs; a worker
// panics once in every lane, then a job of each lane still runs.
// Not parallel (GYST-329): sets the package global PanicRestartDelay.
func TestJobSchedulerAndWorkersRestartAfterPanic(t *testing.T) {
	old := PanicRestartDelay
	PanicRestartDelay = 5 * time.Millisecond
	defer func() { PanicRestartDelay = old }()
	f, loc, _ := newSlotFixture(t)
	var schedPanics atomic.Int32
	var mu sync.Mutex
	ticks := map[string]int{} // worker id -> ticks seen
	f.R.Point = func(p string) {
		if p == "scheduler_tick" {
			if schedPanics.Add(1) == 1 {
				panic("scheduler bug")
			}
			return
		}
		mu.Lock()
		ticks[p]++
		first := ticks[p] == 1
		mu.Unlock()
		if first { // every worker panics once, on its first look
			panic("worker bug")
		}
	}
	f.Clk.Set(time.Date(2026, 12, 1, 6, 0, 10, 0, loc))
	t0 := f.Clk.Now()
	ids := []int64{}
	for i, lane := range []string{repository.LaneCritical, repository.LaneNormal, repository.LaneAI} {
		ids = append(ids, f.enqueue(t, i, "lane."+lane, lane, repository.ClassInternal, t0))
	}
	f.R.Start(context.Background())
	waitForJobs(t, "the six-hour job and the lane jobs ran after the panics", func() bool {
		f.Tk.Fire()
		for _, id := range ids {
			if f.state(id) != "done" {
				return false
			}
		}
		return n1(f.DB, `SELECT count(*) FROM jobs WHERE kind='recon.six_hour' AND state='done'`) == 1
	})
	// Every one of the 8 workers panicked once and then looked again.
	waitForJobs(t, "every worker restarted", func() bool {
		f.Tk.Fire()
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, c := range ticks {
			if c >= 2 {
				n++
			}
		}
		return len(ticks) == 8 && n == 8
	})
	if schedPanics.Load() < 2 {
		t.Fatalf("VACUOUS: scheduler ticks %d", schedPanics.Load())
	}
}

// Item 4 (GATE J2-3): the write lock is busy for longer than the lease, so
// renewals fail. The effect is sent once, nothing doubles, and no job stays
// open once the lock is back.
func TestJobsRenewalsFailWhileTheLockIsBusy(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("long")
	}
	env := newJobsEnv(t)
	env.DB.SetMaxOpenConns(4)
	p := newJobsProvider(t, func() time.Duration { return 1500 * time.Millisecond })
	// Real time plus an offset the test moves forward once the lock is back, so a
	// job waiting out its retry backoff (1 minute and more) is due again.
	var skew atomic.Int64
	clk := func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	e := NewJobEngine(env.Repo, env.Mark, clk, 600*time.Millisecond) // renewal every 200 ms
	e.SetGate(env.Gate)
	e.RegisterAdapter(&fakeAdapter{url: p.srv.URL, client: &http.Client{Timeout: 5 * time.Second}})
	probeKinds(t, e, time.Minute)
	now := clk()
	for i := 1; i <= 4; i++ {
		addProbeJob(t, env.Repo, i, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, now, now.Add(time.Hour))
		addProbeJob(t, env.Repo, 100+i, "probe.internal", repository.LaneNormal, repository.ClassInternal, 0, now, now)
	}
	// Another connection takes the write lock the moment the first sending row is
	// committed (the repository hook runs right after that commit) and keeps it
	// past the 5 s busy timeout, so the renewals and the settles of the sends in
	// flight fail instead of waiting.
	holder, err := env.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// A second handle reads the proof: env.DB has 4 pooled connections that blocked
	// writers can all hold.
	side, err := db.Open(env.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { side.Close() })
	var once atomic.Bool
	hooked := make(chan struct{}) // closed when the first send has committed 'sending'
	released := make(chan struct{})
	var heldID int64
	var heldToken, proof string
	env.Repo.SetJobsHook(func(p string) {
		if p == "after_sending_commit" && once.CompareAndSwap(false, true) {
			close(hooked)
			// the job whose effect was just committed 'sending', and its claim
			side.QueryRow(`SELECT j.id, j.claim_token FROM job_effects e JOIN jobs j ON j.id = e.job_id
 WHERE e.state = 'sending' AND j.state = 'running' ORDER BY e.id LIMIT 1`).Scan(&heldID, &heldToken)
			if _, err := holder.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
				t.Error(err)
			}
			time.AfterFunc(7*time.Second, func() {
				// Just before the lock goes: the lease has run out while the owner still
				// holds the job (no renewal or claim could write), which is what the
				// test needs. Whether a claimer or the owner's renewal wins after the
				// release is both valid and checked by the assertions below.
				var state, token, lease string
				side.QueryRow(`SELECT state, coalesce(claim_token, ''), coalesce(lease_until, '') FROM jobs WHERE id = ?`, heldID).Scan(&state, &token, &lease)
				if heldID == 0 || state != "running" || token != heldToken || lease >= clock.FormatInstant(clk()) {
					proof = fmt.Sprintf("job %d state=%q same claim=%v lease_until=%q now=%q", heldID, state, token == heldToken, lease, clock.FormatInstant(clk()))
				}
				holder.ExecContext(context.Background(), `ROLLBACK`)
				holder.Close()
				close(released)
			})
		}
	})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	for w := 0; w < 4; w++ {
		go func() {
			defer func() { recover(); done <- struct{}{} }()
			for ctx.Err() == nil {
				if ok, _ := e.ClaimAndRun(ctx, repository.LaneNormal); !ok {
					time.Sleep(30 * time.Millisecond)
				}
			}
		}()
	}
	// GYST-352: wait on the hook's own signals. The bounds are only a hang guard
	// (under -race and a loaded CI box the first send can take well over the
	// old 5 s); the pass condition is the signal, never the elapsed time.
	select {
	case <-hooked:
	case <-time.After(2 * time.Minute):
		t.Fatal("VACUOUS: no send in flight")
	}
	select {
	case <-released:
	case <-time.After(2 * time.Minute):
		t.Fatal("the lock was never released")
	}
	if proof != "" {
		t.Fatalf("VACUOUS: the lease did not run out while the owner still held the job: %s", proof)
	}
	// Generous hang guard only: the loop ends as soon as no job is open.
	end := time.Now().Add(3 * time.Minute)
	for time.Now().Before(end) && n1(env.DB, `SELECT count(*) FROM jobs WHERE state IN ('ready','running')`) > 0 {
		skew.Add(int64(3 * time.Minute)) // retries wait 1, 5, 30 min: every pass makes the next due
		time.Sleep(300 * time.Millisecond)
	}
	stop()
	for w := 0; w < 4; w++ {
		<-done
	}
	if _, doubled := p.counts(); doubled != 0 {
		t.Fatalf("%d keys reached the provider twice", doubled)
	}
	if open := n1(env.DB, `SELECT count(*) FROM jobs WHERE state IN ('ready','running')`); open != 0 {
		t.Fatalf("%d jobs stuck open after the lock came back", open)
	}
	if twice := n1(env.DB, `SELECT count(*) FROM (SELECT job_id FROM probe_runs GROUP BY job_id HAVING count(*)>1)`); twice != 0 {
		t.Fatalf("%d DB-only jobs ran twice", twice)
	}
	// A send the lock cut off is unknown (it may have gone out), never "not sent":
	// not_sent would let a later run send it again. A job that ran past its own 1 h
	// expires_at (the skew loop moves 3 minutes a pass) ends "not_sent, expired":
	// that is the expiry rule, not a lost lease, so it is left out.
	if n := n1(env.DB, `SELECT count(*) FROM job_effects WHERE state IN ('not_sent','planned') AND coalesce(code, '') <> 'expired'`); n != 0 {
		t.Fatalf("%d effects were recovered as not sent or still planned after a lost lease", n)
	}
	jobsReport(t, env.DB, p, "busy lock")
}

// Security LOW 1: an adapter that cannot query must not make a recheck job
// every minute for ever. 120 fake minutes of ticks with an unknown effect
// whose adapter has no query: no recheck job.
func TestJobNoQueryAdapterMakesNoRecheckJobs(t *testing.T) {
	t.Parallel()
	f, loc, _ := newSlotFixture(t)
	f.P.status.Store(500) // fakeAdapter without a query function, as the fixture registers it
	f.Clk.Set(time.Date(2026, 12, 1, 7, 0, 0, 0, loc))
	f.R.Start(context.Background())
	waitForJobs(t, "slot and steps done", func() bool {
		f.Tk.Fire()
		return n1(f.DB, `SELECT count(*) FROM jobs WHERE kind IN ('recon.six_hour','recon.effects','recon.training','recon.freshness') AND state='done'`) == 4
	})
	id := addProbeJob(t, f.Repo, 1, "probe.effect", repository.LaneNormal, repository.ClassEffect, 1, f.Clk.Now(), f.Clk.Now().Add(10*time.Hour))
	waitForJobs(t, "the send ended unknown", func() bool {
		f.Tk.Fire()
		return effectStateOf(f.DB, id) == "unknown"
	})
	for i := 0; i < 120; i++ {
		f.Clk.Add(time.Minute)
		f.Tk.Fire()
		time.Sleep(3 * time.Millisecond)
	}
	if n := n1(f.DB, `SELECT count(*) FROM jobs WHERE dedupe_key LIKE 'recon.effects.recheck:%'`); n != 0 {
		t.Fatalf("%d recheck jobs for an adapter that cannot query", n)
	}
}

// Security LOW 2: two callers at the same moment (the six-hour step and a
// recheck job) ask the provider once and count the check once.
func TestJobConcurrentReconcileCountsOneCheck(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.P.status.Store(500)
	var asked atomic.Int32
	gate := make(chan struct{})
	f.Ad.query = func(repository.Effect) (QueryAnswer, error) {
		asked.Add(1)
		<-gate // hold the first asker so the second one arrives while it is in flight
		return QueryFound, nil
	}
	id := f.effectJob(t, 1)
	f.run(t)
	f.At = f.At.Add(61 * time.Second)
	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() { n, _ := f.E.ReconcileUnknown(f.ctx); done <- n }()
	}
	pollUntil(2*time.Second, func() bool { return asked.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	close(gate)
	<-done
	<-done
	if asked.Load() != 1 {
		t.Fatalf("the provider was asked %d times for one check", asked.Load())
	}
	if c := n1(f.DB, `SELECT checks FROM job_effects WHERE job_id=?`, id); c != 1 {
		t.Fatalf("checks = %d, want 1", c)
	}
}

// The claim itself: two callers that read the same check count get one claim.
func TestJobEffectCheckIsClaimedOnce(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.P.status.Store(500)
	id := f.effectJob(t, 1)
	f.run(t)
	var eid int64
	f.DB.QueryRow(`SELECT id FROM job_effects WHERE job_id=?`, id).Scan(&eid)
	first, err1 := f.Repo.RecordEffectCheck(f.ctx, eid, 0)
	second, err2 := f.Repo.RecordEffectCheck(f.ctx, eid, 0)
	if err1 != nil || err2 != nil || !first || second {
		t.Fatalf("claims %v %v (errors %v %v), want true false", first, second, err1, err2)
	}
	if c := n1(f.DB, `SELECT checks FROM job_effects WHERE id=?`, eid); c != 1 {
		t.Fatalf("checks = %d, want 1", c)
	}
}
