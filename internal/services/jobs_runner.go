package services

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"lifeops-tracker/internal/panicsafe"
	"lifeops-tracker/internal/repository"
)

// The three lanes (GYST-200 c1, c5, c7). Each lane has its own workers and
// claims only its own jobs, so a lane that is stuck on slow or hung work
// cannot hold up another: critical notifications run with no AI dependency.
// Lane sizes: 4 critical, 2 normal, 2 AI. Tick 5 s.
//
// This file imports no AI, meter or HTTP client code (an AST guard test): a
// critical job must go out when every AI worker is blocked.

// LaneSizes are the workers per lane.
var LaneSizes = map[string]int{repository.LaneCritical: 4, repository.LaneNormal: 2, repository.LaneAI: 2}

// Tick is the claim interval.
const Tick = 5 * time.Second

// Ticker supplies a tick channel per worker; tests inject their own.
type Ticker func() (<-chan time.Time, func())

// SystemTicker is the production ticker.
func SystemTicker() (<-chan time.Time, func()) {
	t := time.NewTicker(Tick)
	return t.C, t.Stop
}

// JobRunner owns the lane workers.
type JobRunner struct {
	e      *JobEngine
	ticker Ticker
	// ReplaceAfter is how long one job may hold a worker before the worker is
	// replaced (N11): the largest MaxRun plus the 30 s lease. A var for tests.
	ReplaceAfter time.Duration
	// Replaced counts replaced workers (N11). It is logged and read by tests; it is
	// not shown on the page.
	Replaced  atomic.Int32
	workerSeq atomic.Int32
	// Loc is the application zone; when set the runner also makes the
	// six-hour slot job and the daily prune job (at start and on every tick).
	Loc *time.Location
	// Point is the test hook (a panic in it is how the restart tests stop the
	// scheduler or a worker); nil in production.
	Point func(string)

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

// NewJobRunner builds a runner; start it with Start after the listener is bound.
func NewJobRunner(e *JobEngine, ticker Ticker) *JobRunner {
	if ticker == nil {
		ticker = SystemTicker
	}
	return &JobRunner{e: e, ticker: ticker, ReplaceAfter: 5*time.Minute + 30*time.Second}
}

// Start launches the workers. It returns at once. A second call does nothing.
func (r *JobRunner) Start(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return
	}
	r.started = true
	ctx, r.cancel = context.WithCancel(ctx)
	for lane, n := range LaneSizes {
		for i := 0; i < n; i++ {
			r.spawn(ctx, lane)
		}
	}
	if r.Loc != nil {
		r.wg.Add(1)
		go r.scheduler(ctx)
	}
}

// scheduler makes the due slot job at start (the catch-up after downtime) and
// on every tick. EnsureSlot is idempotent by dedupe key.
func (r *JobRunner) scheduler(ctx context.Context) {
	defer r.wg.Done()
	r.supervise(ctx, "scheduler", func() { r.schedulerLoop(ctx) })
}

// PanicRestartDelay is the pause before a panicked scheduler or worker starts
// again. A var so tests do not wait.
var PanicRestartDelay = time.Second

// supervise runs body and, when it panics, logs type and place only and starts
// it again (GYST-200 code review: a caught panic used to end the scheduler or
// worker for the life of the process, so no six-hour job or claim ever ran
// again). It returns when body returns normally or ctx ends.
func (r *JobRunner) supervise(ctx context.Context, name string, body func()) {
	for ctx.Err() == nil {
		if !r.runGuarded(name, body) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(PanicRestartDelay):
		}
	}
}

// runGuarded reports whether body panicked.
func (r *JobRunner) runGuarded(name string, body func()) (panicked bool) {
	defer func() {
		if rec := recover(); rec != nil {
			typ, at := panicsafe.Describe(rec)
			slog.Error("job "+name+" panicked and restarts", "event", "jobs."+name+"_panic", "type", typ, "at", at)
			panicked = true
		}
	}()
	body()
	return false
}

func (r *JobRunner) schedulerLoop(ctx context.Context) {
	ticks, stop := r.ticker()
	defer stop()
	for {
		if r.Point != nil {
			r.Point("scheduler_tick")
		}
		now := r.e.now()
		if _, _, err := EnsureSlot(ctx, r.e.repo, r.Loc, now); err != nil && ctx.Err() == nil {
			slog.Warn("job slot not made", "event", "jobs.slot_failed")
		}
		day := now.In(r.Loc).Format("2006-01-02")
		if _, _, err := r.e.repo.EnqueueJob(ctx, repository.JobSpec{Kind: PruneKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
			DedupeKey: "jobs.prune:" + day, Origin: "schedule", Due: now, Now: now}); err != nil && ctx.Err() == nil {
			slog.Warn("job prune not made", "event", "jobs.prune_failed")
		}
		r.enqueueUnknownRecheck(ctx, now)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// enqueueUnknownRecheck makes a provider-query job when an effect in doubt is
// due for its 1, 5 or 30 minute check, at most one per minute (the dedupe key),
// so the check does not wait for the six-hour slot. It makes no row when
// nothing is due, so an idle server writes nothing here.
func (r *JobRunner) enqueueUnknownRecheck(ctx context.Context, now time.Time) {
	due, err := r.e.UnknownCheckDue(ctx)
	if err != nil || !due {
		return
	}
	if _, _, err := r.e.repo.EnqueueJob(ctx, repository.JobSpec{Kind: ReconEffectsKind, Lane: repository.LaneNormal, Class: repository.ClassRead,
		DedupeKey: "recon.effects.recheck:" + strconv.FormatInt(now.Unix()/60, 10), Origin: "schedule", Due: now, Now: now}); err != nil && ctx.Err() == nil {
		slog.Warn("job recheck not made", "event", "jobs.recheck_failed")
	}
}

func (r *JobRunner) spawn(ctx context.Context, lane string) {
	r.wg.Add(1)
	go r.worker(ctx, lane)
}

// Close stops the workers and waits for them for at most d. It reports
// whether they all ended in time. A worker stuck in code that ignores its
// context is not waited for beyond d.
func (r *JobRunner) Close(d time.Duration) bool {
	r.mu.Lock()
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() {
		// Same panic rule as the other job goroutines (GYST-200 review LOW): type
		// and place only. done is closed either way so Close still returns.
		defer func() {
			if rec := recover(); rec != nil {
				typ, at := panicsafe.Describe(rec)
				slog.Error("job close panicked", "event", "jobs.close_panic", "type", typ, "at", at)
			}
			close(done)
		}()
		r.wg.Wait()
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// worker claims and runs one job at a time. The job runs in a goroutine of its
// own so a job that ignores its context (and so never returns) is noticed
// after ReplaceAfter: the worker is then replaced once, logged and counted,
// and the old one retires when its job finally returns (N11).
func (r *JobRunner) worker(ctx context.Context, lane string) {
	defer r.wg.Done()
	id := r.workerSeq.Add(1) // names this worker to the test hook across restarts
	r.supervise(ctx, "worker", func() { r.workerLoop(ctx, lane, id) })
}

func (r *JobRunner) workerLoop(ctx context.Context, lane string, id int32) {
	ticks, stop := r.ticker()
	defer stop()
	replaced := false
	for {
		for { // drain: claim until nothing is due
			if r.Point != nil {
				r.Point("worker_tick:" + strconv.Itoa(int(id)))
			}
			ran, stuck := r.runOne(ctx, lane)
			if stuck {
				if !replaced && ctx.Err() == nil {
					replaced = true
					r.Replaced.Add(1)
					slog.Warn("job worker replaced", "event", "jobs.worker_replaced", "lane", lane)
					r.spawn(ctx, lane)
				}
				return // this worker is retired; the abandoned job goroutine ends alone
			}
			if !ran || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// runOne returns whether a job ran and whether it overran ReplaceAfter.
func (r *JobRunner) runOne(ctx context.Context, lane string) (ran, stuck bool) {
	type result struct{ ran bool }
	done := make(chan result, 1)
	// The claim goroutine is counted in the runner's wait group (GYST-200 runner
	// fix: Close waited for no in-flight claim). Without it, Close and App.Close
	// returned while a claim was still writing, after the database was closed and
	// its folder removed. Add runs inside a worker, which holds a count itself, so
	// it never races Close's Wait; Close still gives up after its own bound.
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		// The one panic rule for this goroutine (TestEveryGoStatementIsGuarded).
		defer func() {
			if rec := recover(); rec != nil {
				typ, at := panicsafe.Describe(rec)
				slog.Error("job lane panicked", "event", "jobs.lane_panic", "lane", lane, "type", typ, "at", at)
				done <- result{}
			}
		}()
		ok, err := r.e.ClaimAndRun(ctx, lane)
		if err != nil && ctx.Err() == nil {
			slog.Warn("job claim failed", "event", "jobs.claim_failed", "lane", lane) // fixed text: the error can name tables
		}
		done <- result{ok && err == nil}
	}()
	select {
	case res := <-done:
		return res.ran, false
	case <-ctx.Done():
		return false, false
	case <-time.After(r.ReplaceAfter):
		return false, true
	}
}
