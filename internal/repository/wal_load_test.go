package repository

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// GYST-249 c2 and GATE 207-2. Fictional data only: a table of generated
// blobs and numbered rows. "base" is the helper as it was before the queue
// (BEGIN IMMEDIATE on a pooled connection, no admission), kept here verbatim
// in behaviour so both run on identical fixtures in one binary.

func baseImmediateTx(ctx context.Context, database *sql.DB, fn func(conn *sql.Conn) error) error {
	conn, err := database.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	cleanupCtx := context.WithoutCancel(ctx)
	committed := false
	defer func() {
		if committed {
			return
		}
		if _, err := conn.ExecContext(cleanupCtx, "ROLLBACK"); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if _, err := conn.ExecContext(cleanupCtx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(cleanupCtx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func percentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(len(s)-1)*p)]
}

type writeResults struct {
	attempts, commits, lockErrors, otherErrors int
	waits                                      []time.Duration
}

type walResult struct {
	plain, immediate         writeResults
	walBytes                 int64
	pinnedCkpt, releasedCkpt time.Duration
}

// runWriteLoad assigns identical attempt counts and hold times to both arms.
// Direct writers bypass the admission queue via database.ExecContext.
func runWriteLoad(t *testing.T, plain, database *sql.DB, repo *Repository, mode string, writes, workers int) (writeResults, writeResults) {
	t.Helper()
	if mode == "control" {
		repo.queue.gapAfter = 1000 * time.Hour
	}
	ctx := context.Background()
	var mu sync.Mutex
	var direct, immediate writeResults
	record := func(result *writeResults, err error, elapsed time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		result.attempts++
		result.waits = append(result.waits, elapsed)
		switch {
		case err == nil:
			result.commits++
		case isLockErr(err):
			result.lockErrors++
		default:
			result.otherErrors++
			t.Errorf("%s write: %v", mode, err)
		}
	}
	const immediateWorkers, rounds = 6, 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	haveLock := make(chan struct{})
	var first sync.Once
	for w := range immediateWorkers {
		delay := 20 * time.Millisecond
		if w%3 == 0 {
			delay = 200 * time.Millisecond
		}
		wg.Go(func() {
			<-start
			for range rounds {
				body := func(conn *sql.Conn) error {
					first.Do(func() { close(haveLock) })
					time.Sleep(delay)
					_, err := conn.ExecContext(ctx, "INSERT INTO writes (kind) VALUES ('immediate')")
					return err
				}
				began := time.Now()
				var err error
				if mode == "base" {
					err = baseImmediateTx(ctx, database, body)
				} else {
					err = repo.immediateTx(ctx, body)
				}
				record(&immediate, err, time.Since(began))
			}
			// Ensure the direct workers can finish even if no body runs.
			first.Do(func() { close(haveLock) })
		})
	}
	for w := range workers {
		wg.Go(func() {
			<-haveLock
			for n := w; n < writes; n += workers {
				began := time.Now()
				_, err := plain.ExecContext(ctx, "INSERT INTO writes (kind) VALUES ('plain')")
				record(&direct, err, time.Since(began))
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	close(start)
	wg.Wait()
	if direct.attempts != writes || immediate.attempts != immediateWorkers*rounds {
		t.Fatalf("%s: attempted %d direct and %d immediate writes", mode, direct.attempts, immediate.attempts)
	}
	return direct, immediate
}

// runWALFixture grows a WAL of at least walMin bytes under a pinned reader,
// runs `writes` ordinary writes (one attempt each, no retry) from `workers`
// goroutines, then measures the checkpoint with the reader pinned and released.
func runWALFixture(t *testing.T, mode string, writes, workers int, walMin int64) walResult {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wal.db")
	database, err := sql.Open("sqlite", fileDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	database.SetMaxOpenConns(7)
	for _, q := range []string{
		"CREATE TABLE blobs (id INTEGER PRIMARY KEY, data BLOB)",
		"CREATE TABLE writes (id INTEGER PRIMARY KEY, kind TEXT NOT NULL)",
		"INSERT INTO blobs (data) VALUES (zeroblob(10))",
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	// The pinned reader stops any checkpoint from passing its snapshot.
	reader, err := database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := reader.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM blobs").Scan(&n); err != nil {
		t.Fatal(err)
	}
	walPath := path + "-wal"
	for i := 0; ; i++ {
		if _, err := database.Exec("INSERT INTO blobs (data) VALUES (randomblob(1048576))"); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(walPath); err == nil && fi.Size() >= walMin {
			break
		}
		if i > 400 {
			t.Fatal("WAL did not reach the target size")
		}
	}
	var res walResult
	if fi, err := os.Stat(walPath); err != nil || fi.Size() < walMin {
		t.Fatalf("WAL size %v, %v; want at least %d", fi, err, walMin)
	}

	plain, err := sql.Open("sqlite", fileDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	plain.SetMaxOpenConns(workers)
	res.plain, res.immediate = runWriteLoad(t, plain, database, New(database), mode, writes, workers)

	if fi, err := os.Stat(walPath); err == nil {
		res.walBytes = fi.Size()
	}

	ckpt := func() time.Duration {
		start := time.Now()
		var busy, logf, ck int
		if err := database.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logf, &ck); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	res.pinnedCkpt = ckpt()
	if _, err := reader.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	reader.Close()
	start := time.Now()
	var busy, logf, ck int
	if err := database.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logf, &ck); err != nil || busy != 0 {
		t.Fatalf("released checkpoint: busy=%d %v", busy, err)
	}
	res.releasedCkpt = time.Since(start)

	for kind, result := range map[string]writeResults{"plain": res.plain, "immediate": res.immediate} {
		var rows int
		if err := database.QueryRow("SELECT count(*) FROM writes WHERE kind = ?", kind).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != result.commits {
			t.Fatalf("%s: durable rows %d, commits %d", kind, rows, result.commits)
		}
	}

	var integrity string
	if err := database.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check: %q %v", integrity, err)
	}
	fk, err := database.Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fk.Next() {
		t.Fatal("foreign_key_check reported a violation")
	}
	fk.Close()
	return res
}

func isLockErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "SQLITE_BUSY") || strings.Contains(s, "database is locked") || strings.Contains(s, "(5)") || strings.Contains(s, "(517)")
}

func logWriteResults(t *testing.T, mode, kind string, r writeResults) {
	t.Helper()
	t.Logf("%s %s: attempts=%d commits=%d lockErrors=%d otherErrors=%d wait p50=%v p99=%v max=%v",
		mode, kind, r.attempts, r.commits, r.lockErrors, r.otherErrors,
		percentile(r.waits, .5), percentile(r.waits, .99), percentile(r.waits, 1))
}

// c2: 1,000 ordinary writes under competing immediate writes on each 100 MiB WAL.
func TestWALHundredMBThousandWritesNoFailures(t *testing.T) {
	if os.Getenv("GYST_WAL_LOAD") != "1" {
		t.Skip("opt-in: set GYST_WAL_LOAD=1 to grow two 100 MiB WALs")
	}
	const walMin = 100 << 20
	base := runWALFixture(t, "base", 1000, 8, walMin)
	candidate := runWALFixture(t, "candidate", 1000, 8, walMin)
	for mode, r := range map[string]walResult{"base": base, "candidate": candidate} {
		logWriteResults(t, mode, "plain", r.plain)
		logWriteResults(t, mode, "immediate", r.immediate)
		t.Logf("%s: WAL bytes=%d checkpoint pinned=%v released=%v", mode, r.walBytes, r.pinnedCkpt, r.releasedCkpt)
	}
	if candidate.plain.commits != 1000 || candidate.immediate.commits < base.immediate.commits {
		t.Fatalf("candidate committed %d/1000 plain writes and %d/%d immediate writes (base committed %d immediate writes)",
			candidate.plain.commits, candidate.immediate.commits, candidate.immediate.attempts, base.immediate.commits)
	}
}

// GATE 207-2 uses a short busy timeout to make lock starvation observable.
func TestGate2072OrdinaryWriters(t *testing.T) {
	if os.Getenv("GYST_GATE") != "1" {
		t.Skip("opt-in: set GYST_GATE=1")
	}
	run := func(mode string) (writeResults, writeResults) {
		path := filepath.Join(t.TempDir(), "gate.db")
		database, err := sql.Open("sqlite", fileDSN(path))
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		database.SetMaxOpenConns(6)
		if _, err := database.Exec("CREATE TABLE writes (kind TEXT NOT NULL)"); err != nil {
			t.Fatal(err)
		}
		plain, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(150)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		defer plain.Close()
		plain.SetMaxOpenConns(4)
		direct, immediate := runWriteLoad(t, plain, database, New(database), mode, 120, 4)
		logWriteResults(t, mode, "plain", direct)
		logWriteResults(t, mode, "immediate", immediate)
		return direct, immediate
	}
	base, baseImmediate := run("base")
	candidate, candidateImmediate := run("candidate")
	run("control")
	if candidate.lockErrors > base.lockErrors || candidateImmediate.commits < baseImmediate.commits {
		t.Fatalf("candidate plain busy errors %d (base %d); immediate commits %d (base %d)",
			candidate.lockErrors, base.lockErrors, candidateImmediate.commits, baseImmediate.commits)
	}
}

// Limits (c1): both a plain connection and a second process bypass the FIFO.
func TestQueueLimitsPlainWriterAndSecondProcess(t *testing.T) {
	path := newWritesFile(t)
	p := openCountedPool(t, path, 3, 0, nil)
	measure := func(t *testing.T) {
		t.Helper()
		start := time.Now()
		if err := p.repo.immediateTx(context.Background(), func(*sql.Conn) error { return nil }); err != nil {
			t.Fatal(err)
		}
		t.Logf("critical writer waited %v behind a bypass writer", time.Since(start))
	}
	t.Run("plain connection", func(t *testing.T) {
		ctx := context.Background()
		conn, err := p.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		released := make(chan error, 1)
		timer := time.AfterFunc(200*time.Millisecond, func() {
			_, err := conn.ExecContext(ctx, "ROLLBACK")
			released <- err
		})
		defer func() {
			if !timer.Stop() {
				if err := <-released; err != nil {
					t.Error(err)
				}
			}
		}()
		measure(t)
	})
	t.Run("second process", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperHoldWriteLock$", "-test.v")
		cmd.Env = append(os.Environ(), "GYST_LOCK_HOLD_MS=700", "GYST_LOCK_DB="+path)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ready := make(chan struct{})
		done := make(chan struct{})
		var childErr error
		go func() {
			defer close(done)
			scanner := bufio.NewScanner(out)
			for scanner.Scan() {
				if scanner.Text() == "LOCKED" {
					close(ready)
				}
			}
			readErr := scanner.Err()
			childErr = cmd.Wait()
			if childErr == nil {
				childErr = readErr
			}
		}()
		defer func() {
			cancel()
			<-done
		}()
		select {
		case <-ready:
		case <-done:
			t.Fatalf("helper exited before taking the lock: %v", childErr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for helper lock")
		}
		measure(t)
		<-done
		if childErr != nil {
			t.Fatalf("helper process failed: %v", childErr)
		}
	})
}

func TestHelperHoldWriteLock(t *testing.T) {
	ms := os.Getenv("GYST_LOCK_HOLD_MS")
	if ms == "" {
		t.Skip("helper process only")
	}
	var d int
	fmt.Sscanf(ms, "%d", &d)
	database, err := sql.Open("sqlite", fileDSN(os.Getenv("GYST_LOCK_DB")))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	conn, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Println("LOCKED")
	time.Sleep(time.Duration(d) * time.Millisecond)
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}
