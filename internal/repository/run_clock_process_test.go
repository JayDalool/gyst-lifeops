package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
)

// GYST-202 R0, tests the review asked for (B17): two real processes on one
// database file, the monotonic reading taken inside the write lock, a process
// killed in the middle of a tick, and 200,000 rows pruned in batches while a
// writer keeps writing. Made-up rows only.

// TestRunClockProcessChild is the child of the two-process test: this test
// binary run again with GYST_RUNCLOCK_CHILD set. It ticks the real counter on the
// real monotonic clock every 20 ms for GYST_RUNCLOCK_MS, then exits.
func TestRunClockProcessChild(t *testing.T) {
	path := os.Getenv("GYST_RUNCLOCK_CHILD")
	if path == "" {
		t.Skip("child process only")
	}
	ms, err := strconv.Atoi(os.Getenv("GYST_RUNCLOCK_MS"))
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	read := clock.Monotonic()
	k := New(database).NewRunClock(read)
	failed := 0
	for read() < time.Duration(ms)*time.Millisecond {
		if err := k.Tick(context.Background()); err != nil {
			failed++ // a failed tick counts nothing until the next baseline: late, never early
		}
		time.Sleep(20 * time.Millisecond)
	}
	fmt.Printf("failed ticks: %d\n", failed)
}

// Two processes run at the same time on the same file, each ticking every 20 ms.
// The counter may never show more than the real time that passed from before the
// first one started to after the last one ended: no stretch of time is counted
// twice. Without the nonce check each process counts its own time and the counter
// shows about twice the real time (the plan's F4: 4 times with 4 writers).
func TestRunClockTwoRealProcessesNeverCountTheSameTime(t *testing.T) {
	if testing.Short() {
		t.Skip("starts two processes for 5 s")
	}
	path := filepath.Join(t.TempDir(), "two.db")
	migratedDBAt(t, path).Close()
	read := clock.Monotonic()
	begin := read()
	var wg sync.WaitGroup
	outs := make([][]byte, 2)
	errs := make([]error, 2)
	for i := range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunClockProcessChild$", "-test.v")
		cmd.Env = append(os.Environ(), "GYST_RUNCLOCK_CHILD="+path, "GYST_RUNCLOCK_MS=5000")
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], errs[i] = cmd.CombinedOutput()
		}()
	}
	wg.Wait()
	span := read() - begin
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("child %d: %v\n%s", i, errs[i], outs[i])
		}
		t.Logf("child %d: %s", i, strings.TrimSpace(lastLine(string(outs[i]), "failed ticks")))
	}
	reopened, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var seconds int64
	if err := reopened.QueryRow(`SELECT seconds FROM run_clock`).Scan(&seconds); err != nil {
		t.Fatal(err)
	}
	t.Logf("counted %d s in %v of real time", seconds, span)
	if seconds > int64(span/time.Second) {
		t.Fatalf("counted %d s in %v of real time: two processes counted the same time", seconds, span)
	}
	if seconds < 1 {
		t.Fatalf("counted %d s in %v: the processes did not count at all", seconds, span)
	}
}

func lastLine(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return "(no " + prefix + " line)"
}

// The monotonic reading must be taken while this process holds the write lock:
// read before it, a process that waited for the lock counts the wait that another
// process already counted (the plan's F4: 60,000 of 45,000 s). Each reading here
// probes the lock from a second connection that does not wait; the probe must
// find it held every time.
func TestRunClockReadsTheMonotonicClockInsideTheWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.db")
	database := migratedDBAt(t, path)
	t.Cleanup(func() { database.Close() })
	probe, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	probe.SetMaxOpenConns(1)
	lockHeld := func() bool {
		conn, err := probe.Conn(context.Background())
		if err != nil {
			t.Error(err)
			return false
		}
		defer conn.Close()
		if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			return strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked")
		}
		if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
			t.Error(err)
		}
		return false
	}
	var at time.Duration
	calls, outside := 0, 0
	k := New(database).NewRunClock(func() time.Duration {
		calls++
		if !lockHeld() {
			outside++
		}
		at += 5 * time.Minute
		return at
	})
	for range 3 {
		if err := k.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls < 3 || outside != 0 {
		t.Fatalf("%d of %d monotonic readings were taken without the write lock", outside, calls)
	}
}

// TestRunClockKillChild dies at one point of a tick (GYST_RUNCLOCK_KILL), by
// SIGKILL, so no deferred ROLLBACK and no Close run.
func TestRunClockKillChild(t *testing.T) {
	point := os.Getenv("GYST_RUNCLOCK_KILL")
	if point == "" {
		t.Skip("child process only")
	}
	die := func() {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
	database := sql.OpenDB(immediateTestConnector{dsn: os.Getenv("GYST_RUNCLOCK_DB"), exec: func(ctx context.Context, e driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		res, err := e.ExecContext(ctx, q, a)
		if (point == "after_counter_update" && strings.HasPrefix(q, "UPDATE run_clock")) ||
			(point == "after_mark_insert" && strings.HasPrefix(q, "INSERT INTO run_marks")) {
			die() // the statement ran inside the open transaction; COMMIT never comes
		}
		return res, err
	}})
	defer database.Close()
	var at time.Duration
	k := New(database).NewRunClock(func() time.Duration {
		if point == "in_lock" {
			die() // BEGIN IMMEDIATE done, nothing written yet
		}
		at += 5 * time.Minute
		return at
	})
	for range 2 { // a baseline (it marks the new chat id), then a tick that counts
		if err := k.Tick(context.Background()); err != nil {
			os.Exit(1)
		}
	}
	if point == "after_commit" {
		die()
	}
	os.Exit(1)
}

// A process killed at any point of a tick leaves a database that opens and
// passes integrity_check, holds no write lock, keeps exactly one counter row,
// and has only what a COMMIT completed. The next process starts a new baseline
// and so credits nothing of the killed one's time.
func TestRunClockKilledInTheMiddleOfATick(t *testing.T) {
	for _, tc := range []struct {
		point     string
		seconds   int64 // counter after the kill; the parent left it at 300
		chatMarks int
	}{
		{"in_lock", 300, 0},
		{"after_mark_insert", 300, 0},
		{"after_counter_update", 300, 1},
		{"after_commit", 600, 1},
	} {
		t.Run(tc.point, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "kill.db")
			setup := migratedDBAt(t, path)
			r := New(setup)
			addAudit(t, r, atDay(0))
			m := &fakeMono{}
			k := r.NewRunClock(m.read)
			tick(t, k, m, 0)
			tick(t, k, m, 5*time.Minute)
			if _, err := setup.Exec(`INSERT INTO health_coach_messages (role, text, created_at) VALUES ('user', 'made-up', ?)`, atDay(0)); err != nil {
				t.Fatal(err)
			}
			setup.Close()

			cmd := exec.Command(os.Args[0], "-test.run=^TestRunClockKillChild$")
			cmd.Env = append(os.Environ(), "GYST_RUNCLOCK_KILL="+tc.point, "GYST_RUNCLOCK_DB="+path)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("child did not die at %s: %v\n%s", tc.point, err, out)
			}
			if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
				t.Fatalf("want SIGKILL at %s, got %v\n%s", tc.point, ee, out)
			}

			reopened, err := db.Open(path)
			if err != nil {
				t.Fatalf("reopen after kill: %v", err)
			}
			defer reopened.Close()
			var integrity string
			if err := reopened.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
				t.Fatalf("integrity_check: %q, %v", integrity, err)
			}
			after := New(reopened)
			lockIsFree(t, after)
			var rows, chat int
			var seconds int64
			if err := reopened.QueryRow(`SELECT (SELECT count(*) FROM run_clock), (SELECT max(seconds) FROM run_clock), (SELECT count(*) FROM run_marks WHERE type = 'coach_chat')`).Scan(&rows, &seconds, &chat); err != nil {
				t.Fatal(err)
			}
			if rows != 1 || seconds != tc.seconds || chat != tc.chatMarks {
				t.Fatalf("after a kill at %s: %d counter rows, %d s, %d chat marks; want 1, %d, %d", tc.point, rows, seconds, chat, tc.seconds, tc.chatMarks)
			}
			m2 := &fakeMono{at: time.Hour}
			k2 := after.NewRunClock(m2.read)
			tick(t, k2, m2, 0) // a new process: baseline only
			if got := counter(t, after); got != tc.seconds {
				t.Fatalf("the first tick after the kill counted %d s of the killed process's time", got-tc.seconds)
			}
			tick(t, k2, m2, 5*time.Minute)
			if got := counter(t, after); got != tc.seconds+300 {
				t.Fatalf("counter %d after the next tick, want %d", got, tc.seconds+300)
			}
		})
	}
}

// 200,000 old rows are pruned in batches of 2,000 while two writers add an
// audit row every 10 ms: one through the write queue (GYST-207, as the app's own
// writers do) and one on a plain connection, as sign-in does (InsertAuditEvent).
// Every old row goes and every row written stays. The queued writer gets a turn
// after at most a batch or two, so its longest wait is a small part of the run;
// with one DELETE over all rows it waited for the whole run (mutant run).
//
// The plain writer has only SQLite's busy wait, which keeps missing the short
// gap between two batches, so the batches do not shorten its wait: it is
// logged, not asserted (up to about 0.8 s measured on 200,000 rows, and one
// SQLITE_BUSY after the 5 s busy timeout when that writer ran in a tight loop).
// That is a stated limit of R0's batches, reported on GYST-202, not hidden here.
func TestPrune200000RowsInBatchesWithWritersAlongside(t *testing.T) {
	if testing.Short() {
		t.Skip("200,000 rows")
	}
	r, m, k := newClockRepo(t)
	if _, err := r.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200000)
INSERT INTO audit_events (at, actor_type, actor_ref, ingress, action, outcome) SELECT ?, 'human', 'x', 'public', 'login.failed', 'denied' FROM n`, atDay(0)); err != nil {
		t.Fatal(err)
	}
	tick(t, k, m, 0)
	warp(t, r, k, 366)

	ctx := context.Background()
	read := clock.Monotonic()
	row := func(ref string) AuditEvent {
		return AuditEvent{At: atDay(400), ActorType: "human", ActorRef: ref, Ingress: "public", Action: "login.failed", Outcome: "denied"}
	}
	writers := map[string]func() error{
		"queued": func() error {
			return r.immediateTx(ctx, func(c *sql.Conn) error {
				e := row("queued")
				_, err := c.ExecContext(ctx, `INSERT INTO audit_events (at, actor_type, actor_ref, ingress, action, outcome) VALUES (?, ?, ?, ?, ?, ?)`, e.At, e.ActorType, e.ActorRef, e.Ingress, e.Action, e.Outcome)
				return err
			})
		},
		"plain": func() error { return r.InsertAuditEvent(ctx, row("plain")) },
	}
	type sample struct{ start, end time.Duration }
	samples := map[string][]sample{}
	errs := map[string]error{}
	var mu sync.Mutex
	stop := make(chan struct{})
	var ready, done sync.WaitGroup
	for name, write := range writers {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				s := sample{start: read()}
				err := write()
				s.end = read()
				mu.Lock()
				if err == nil {
					samples[name] = append(samples[name], s)
				} else if errs[name] == nil {
					errs[name] = err
				}
				mu.Unlock()
				if i == 0 {
					ready.Done()
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	ready.Wait()
	pruneStart := read()
	n, err := r.PruneAuditBatches(ctx, atDay(1), nil, false, 365*24*time.Hour, nil)
	pruneEnd := read()
	close(stop)
	done.Wait()
	took := pruneEnd - pruneStart
	if err != nil || errs["queued"] != nil {
		t.Fatalf("prune err %v, queued writer err %v", err, errs["queued"])
	}
	if errs["plain"] != nil {
		// GYST-369 L5: a lost sign-in audit row during the prune is a failure, not a log line.
		t.Fatalf("plain writer failed an audit insert during the prune: %v", errs["plain"])
	}
	if n != 200000 {
		t.Fatalf("deleted %d rows, want 200000", n)
	}
	// A write counts for the prune if it overlapped it at all, so one that was
	// held until the prune ended is measured too.
	worst := map[string]time.Duration{}
	for name, list := range samples {
		for _, s := range list {
			if s.start < pruneEnd && s.end > pruneStart {
				worst[name] = max(worst[name], s.end-s.start)
			}
		}
		var stored int
		if err := r.db.QueryRow(`SELECT count(*) FROM audit_events WHERE actor_ref = ?`, name).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != len(list) {
			t.Fatalf("%s writer: %d rows stored, %d written", name, stored, len(list))
		}
	}
	var left int
	if err := r.db.QueryRow(`SELECT count(*) FROM audit_events WHERE actor_ref = 'x'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d old rows left (err %v)", left, err)
	}
	t.Logf("pruned %d rows in %v; longest wait: queued writer %v, plain writer %v", n, took, worst["queued"], worst["plain"])
	if worst["queued"] > took/4 {
		t.Fatalf("the queued writer waited %v of a %v prune: the prune held the lock in one piece", worst["queued"], took)
	}
}
