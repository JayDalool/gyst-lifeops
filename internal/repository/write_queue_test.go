package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// GYST-249 tests. All data is synthetic: a one-column table in a temp file.

// countingConnector counts opened connections and BEGIN IMMEDIATE statements
// for one pool, so a test can show a waiter has not reached the database.
type countingConnector struct {
	dsn        string
	connects   *atomic.Int32
	begins     *atomic.Int32
	connDelay  time.Duration
	onClose    func()
	connectErr func() error
	queryErr   func(string) error
	exec       func(context.Context, driver.ExecerContext, string, []driver.NamedValue) (driver.Result, error)
}

func (c countingConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	if c.connectErr != nil {
		if err := c.connectErr(); err != nil {
			return nil, err
		}
	}
	if c.connDelay > 0 {
		time.Sleep(c.connDelay)
	}
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	c.connects.Add(1)
	return countingConn{Conn: conn, c: c}, nil
}

type countingConn struct {
	driver.Conn
	c countingConnector
}

func (c countingConn) Close() error {
	if c.c.onClose != nil {
		c.c.onClose()
	}
	return c.Conn.Close()
}

func (c countingConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	if q == "BEGIN IMMEDIATE" {
		c.c.begins.Add(1)
	}
	if c.c.exec != nil {
		return c.c.exec(ctx, c.Conn.(driver.ExecerContext), q, a)
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

func (c countingConn) QueryContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Rows, error) {
	if c.c.queryErr != nil {
		if err := c.c.queryErr(q); err != nil {
			return nil, err
		}
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, a)
}

func fileDSN(path string) string {
	return "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
}

type countedPool struct {
	db       *sql.DB
	repo     *Repository
	connects *atomic.Int32
	begins   *atomic.Int32
}

func openCountedPool(t *testing.T, path string, maxConns int, delay time.Duration, exec func(context.Context, driver.ExecerContext, string, []driver.NamedValue) (driver.Result, error)) countedPool {
	return openCountedPoolClose(t, path, maxConns, delay, exec, nil)
}

func openCountedPoolClose(t *testing.T, path string, maxConns int, delay time.Duration, exec func(context.Context, driver.ExecerContext, string, []driver.NamedValue) (driver.Result, error), onClose func()) countedPool {
	t.Helper()
	p := countedPool{connects: new(atomic.Int32), begins: new(atomic.Int32)}
	p.db = sql.OpenDB(countingConnector{dsn: fileDSN(path), connects: p.connects, begins: p.begins, connDelay: delay, exec: exec, onClose: onClose})
	t.Cleanup(func() { p.db.Close() })
	p.db.SetMaxOpenConns(maxConns)
	p.repo = New(p.db)
	return p
}

func newWritesFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "queue.db")
	seed, err := sql.Open("sqlite", fileDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()
	if _, err := seed.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func queueOf(t *testing.T, r *Repository) *writeQueue {
	t.Helper()
	if err := r.immediateTx(context.Background(), func(*sql.Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return r.queue.Load()
}

func countWrites(t *testing.T, database *sql.DB) int {
	t.Helper()
	var n int
	if err := database.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// c1: the criterion's three loads, over two pools for one file. A later
// waiter must not reach the database before its handoff, and the waiting
// critical writer must get BEGIN within a bound that follows the machine.
//
// GYST-263: the bound used to be a fixed 1 s, which a loaded CI runner broke
// with no bug present: the bodies sleep longer, and the gap rule then adds
// more 110 ms gaps. Each rep now first runs the same bodies one at a time
// (same pools, same work, no queue contention) and the limit is
// max(1 s, 2*baseline + one gap per gapAfter of chain time). Still proved on
// every rep, never retried: strict FIFO order, no BEGIN before handoff, the
// critical marker row, and that the chain pays at most the gap rule's cost
// over the serial work, so a gap before every handoff or a lost handoff still
// fails. No longer measured: absolute wall time on a loaded runner.
func TestImmediateTxFIFOAdmissionAndCriticalWait(t *testing.T) {
	type load struct {
		name   string
		bodies []time.Duration
	}
	short := func(n int) []time.Duration {
		out := make([]time.Duration, n)
		for i := range out {
			out[i] = 20 * time.Millisecond
		}
		return out
	}
	loads := []load{
		{"ten 20ms writers", short(10)},
		{"one 200ms writer", []time.Duration{200 * time.Millisecond}},
		{"both back to back", append(short(10), 200*time.Millisecond)},
	}
	const reps = 5
	for _, ld := range loads {
		t.Run(ld.name, func(t *testing.T) {
			var waits []time.Duration
			var lastBaseline, lastLimit time.Duration
			for rep := 0; rep < reps; rep++ {
				path := newWritesFile(t)
				a := openCountedPool(t, path, 2, 0, nil)
				b := openCountedPool(t, path, 2, 0, nil)
				qa, qb := queueOf(t, a.repo), queueOf(t, b.repo)
				if qa != qb {
					t.Fatal("two pools for one file got two queues")
				}
				// Serial baseline for this rep (id -2 keeps the marker check intact).
				baseStart := time.Now()
				for i, d := range ld.bodies {
					repo := a.repo
					if i%2 == 1 {
						repo = b.repo
					}
					d := d
					if err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
						time.Sleep(d)
						_, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (-2)")
						return err
					}); err != nil {
						t.Fatalf("baseline writer failed: %v", err)
					}
				}
				baseline := time.Since(baseStart)
				limit := 2*baseline + writeQueueGapFor*(1+2*baseline/writeQueueGapAfter)
				if limit < time.Second {
					limit = time.Second
				}
				beginsBefore := b.begins.Load()
				var orderMu sync.Mutex
				var order []int
				mark := func(id int) { orderMu.Lock(); order = append(order, id); orderMu.Unlock() }

				// A holder keeps the turn while the others enroll in order.
				hold := make(chan struct{})
				holderIn := make(chan struct{})
				var wg sync.WaitGroup
				errs := make(chan error, len(ld.bodies)+2)
				wg.Add(1)
				go func() {
					defer wg.Done()
					errs <- a.repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
						close(holderIn)
						<-hold
						mark(-1)
						return nil
					})
				}()
				<-holderIn
				for i, d := range ld.bodies {
					repo := a.repo
					if i%2 == 1 {
						repo = b.repo
					}
					before := qa.length()
					wg.Add(1)
					go func(id int, d time.Duration, repo *Repository) {
						defer wg.Done()
						errs <- repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
							mark(id)
							time.Sleep(d)
							_, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (?)", id)
							return err
						})
					}(i, d, repo)
					waitFor(t, "writer to enroll", func() bool { return qa.length() == before+1 })
				}
				// A queued waiter has no connection and has not begun.
				if got := b.begins.Load() - beginsBefore; got != 0 {
					t.Fatalf("a queued waiter reached BEGIN before handoff (%d)", got)
				}
				// The critical writer joins last, without a priority jump.
				var critical time.Duration
				critIn := make(chan struct{})
				wg.Add(1)
				go func() {
					defer wg.Done()
					start := time.Now()
					errs <- b.repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
						critical = time.Since(start)
						mark(1000)
						_, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (1000)")
						return err
					})
					close(critIn)
				}()
				waitFor(t, "critical to enroll", func() bool { return qa.length() == len(ld.bodies)+1 })
				close(hold)
				wg.Wait()
				<-critIn
				close(errs)
				for err := range errs {
					if err != nil {
						t.Fatalf("writer failed: %v", err)
					}
				}
				want := []int{-1}
				for i := range ld.bodies {
					want = append(want, i)
				}
				want = append(want, 1000)
				if fmt.Sprint(order) != fmt.Sprint(want) {
					t.Fatalf("acquisition order %v, want %v", order, want)
				}
				if critical > limit {
					t.Fatalf("critical writer waited %v, limit %v (serial baseline %v)", critical, limit, baseline)
				}
				var marker int
				if err := a.db.QueryRow("SELECT count(*) FROM writes WHERE id = 1000").Scan(&marker); err != nil || marker != 1 {
					t.Fatalf("critical marker rows = %d, %v", marker, err)
				}
				waits = append(waits, critical)
				lastBaseline, lastLimit = baseline, limit
			}
			sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
			t.Logf("GYST-249 c1 %s: reps=%d min=%v p50=%v max=%v errors=0 (enrol to BEGIN, limit max(1s, 2*baseline+gaps), last baseline %v, last limit %v)",
				ld.name, reps, waits[0], waits[len(waits)/2], waits[len(waits)-1], lastBaseline, lastLimit)
		})
	}
}

func TestWriteQueueGapRule(t *testing.T) {
	now := time.Unix(0, 0)
	var timers []func()
	var gaps []time.Duration
	q := newWriteQueue()
	q.now = func() time.Time { return now }
	q.after = func(d time.Duration, f func()) { gaps = append(gaps, d); timers = append(timers, f) }

	ctx := context.Background()
	if err := q.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	got := make(chan int, 4)
	for i := 1; i <= 3; i++ {
		i := i
		go func() { _ = q.acquire(ctx); got <- i }()
		waitFor(t, "enroll", func() bool { return q.length() == i })
	}
	q.release() // first contended handoff starts the window
	if v := <-got; v != 1 {
		t.Fatalf("got %d, want 1", v)
	}
	now = now.Add(249 * time.Millisecond)
	q.release() // under 250 ms: no gap
	if v := <-got; v != 2 {
		t.Fatalf("got %d, want 2", v)
	}
	now = now.Add(1 * time.Millisecond)
	q.release() // 250 ms of continuous handoffs: gap before next
	select {
	case v := <-got:
		t.Fatalf("waiter %d was admitted during the gap", v)
	case <-time.After(20 * time.Millisecond):
	}
	if len(gaps) != 1 || gaps[0] != 110*time.Millisecond {
		t.Fatalf("gaps = %v, want one 110ms", gaps)
	}
	// A newcomer during the gap queues behind waiter 3, not ahead of it.
	go func() { _ = q.acquire(ctx); got <- 4 }()
	waitFor(t, "newcomer", func() bool { return q.length() == 2 })
	timers[0]()
	if v := <-got; v != 3 {
		t.Fatalf("after the gap got %d, want 3", v)
	}
	q.release()
	if v := <-got; v != 4 {
		t.Fatalf("got %d, want 4", v)
	}
	q.release()
	if q.held || !q.contendedSince.IsZero() {
		t.Fatal("contention interval did not end when no waiter remained")
	}
}

func TestWriteQueueCancelledWaiterLeavesQueue(t *testing.T) {
	q := newWriteQueue()
	if err := q.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- q.acquire(ctx) }()
	waitFor(t, "enroll", func() bool { return q.length() == 1 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if q.length() != 0 {
		t.Fatal("cancelled waiter still queued")
	}
	q.release()
	if err := q.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	q.release()
}

// Cancel racing the handoff must never lose or duplicate the turn.
func TestWriteQueueCancelRacingHandoffKeepsTurn(t *testing.T) {
	for i := 0; i < 500; i++ {
		q := newWriteQueue()
		_ = q.acquire(context.Background())
		ctx, cancel := context.WithCancel(context.Background())
		res := make(chan error, 1)
		go func() { res <- q.acquire(ctx) }()
		waitFor(t, "enroll", func() bool { return q.length() == 1 })
		go cancel()
		q.release()
		if err := <-res; err == nil {
			q.release() // winner of the race held the turn
		}
		next := make(chan error, 1)
		go func() { next <- q.acquire(context.Background()) }()
		select {
		case err := <-next:
			if err != nil {
				t.Fatal(err)
			}
			q.release()
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: the turn was lost", i)
		}
	}
}

func TestImmediateTxAdmissionCleanup(t *testing.T) {
	ctx := context.Background()
	progress := func(t *testing.T, r *Repository) {
		t.Helper()
		c, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		if err := r.immediateTx(c, func(conn *sql.Conn) error {
			_, err := conn.ExecContext(c, "INSERT INTO writes VALUES (99)")
			return err
		}); err != nil {
			t.Fatalf("no progress after the case: %v", err)
		}
	}

	for _, conns := range []int{1, 2} {
		t.Run(fmt.Sprintf("delayed checkout, %d-connection pool", conns), func(t *testing.T) {
			path := newWritesFile(t)
			p := openCountedPool(t, path, conns, 80*time.Millisecond, nil)
			var wg sync.WaitGroup
			var order []int
			var mu sync.Mutex
			hold := make(chan struct{})
			in := make(chan struct{})
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = p.repo.immediateTx(ctx, func(*sql.Conn) error { close(in); <-hold; return nil })
			}()
			<-in
			q := p.repo.queue.Load()
			for i := 0; i < 3; i++ {
				i := i
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = p.repo.immediateTx(ctx, func(conn *sql.Conn) error {
						mu.Lock()
						order = append(order, i)
						mu.Unlock()
						return nil
					})
				}()
				waitFor(t, "enroll", func() bool { return q.length() == i+1 })
			}
			close(hold)
			wg.Wait()
			if fmt.Sprint(order) != "[0 1 2]" {
				t.Fatalf("order %v", order)
			}
			progress(t, p.repo)
		})
	}

	t.Run("queued cancellation does not leak the turn", func(t *testing.T) {
		path := newWritesFile(t)
		p := openCountedPool(t, path, 2, 0, nil)
		hold, in := make(chan struct{}), make(chan struct{})
		holderDone := make(chan struct{})
		go func() {
			defer close(holderDone)
			_ = p.repo.immediateTx(ctx, func(*sql.Conn) error { close(in); <-hold; return nil })
		}()
		<-in
		q := p.repo.queue.Load()
		cctx, cancel := context.WithCancel(ctx)
		res := make(chan error, 1)
		go func() { res <- p.repo.immediateTx(cctx, func(*sql.Conn) error { return nil }) }()
		waitFor(t, "enroll", func() bool { return q.length() == 1 })
		cancel()
		if err := <-res; !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
		close(hold)
		<-holderDone
		progress(t, p.repo)
	})

	t.Run("cancel after BEGIN returns the cancel and frees the turn", func(t *testing.T) {
		path := newWritesFile(t)
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		armed := atomic.Bool{}
		p := openCountedPool(t, path, 1, 0, func(c context.Context, e driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
			res, err := e.ExecContext(c, q, a)
			if q == "BEGIN IMMEDIATE" && err == nil && armed.Load() {
				cancel() // BEGIN landed; the caller cancels before the body
			}
			return res, err
		})
		queueOf(t, p.repo)
		ran := false
		armed.Store(true)
		err := p.repo.immediateTx(cctx, func(*sql.Conn) error { ran = true; return nil })
		armed.Store(false)
		if !errors.Is(err, context.Canceled) || ran {
			t.Fatalf("err=%v ran=%v", err, ran)
		}
		progress(t, p.repo)
	})

	t.Run("body error, panic and Goexit", func(t *testing.T) {
		path := newWritesFile(t)
		p := openCountedPool(t, path, 1, 0, nil)
		boom := errors.New("boom")
		if err := p.repo.immediateTx(ctx, func(*sql.Conn) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("got %v", err)
		}
		progress(t, p.repo)
		func() {
			defer func() { _ = recover() }()
			_ = p.repo.immediateTx(ctx, func(*sql.Conn) error { panic("synthetic") })
		}()
		progress(t, p.repo)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.repo.immediateTx(ctx, func(*sql.Conn) error { runtime.Goexit(); return nil })
		}()
		<-done
		progress(t, p.repo)
	})

	t.Run("failed rollback releases once and the queue keeps moving", func(t *testing.T) {
		path := newWritesFile(t)
		failRollback := atomic.Bool{}
		var disposals atomic.Int32
		var heldAtDisposal atomic.Int32 // GYST-207 B1: turn must be free when the driver disposes of the connection
		var pool *Repository
		p := openCountedPoolClose(t, path, 2, 0, func(c context.Context, e driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
			if q == "ROLLBACK" && failRollback.Load() {
				return nil, errors.New("synthetic rollback failure")
			}
			return e.ExecContext(c, q, a)
		}, func() {
			if failRollback.Load() && pool != nil {
				disposals.Add(1)
				if q := pool.queue.Load(); q != nil {
					q.mu.Lock()
					if q.held {
						heldAtDisposal.Add(1)
					}
					q.mu.Unlock()
				}
			}
		})
		pool = p.repo
		queueOf(t, p.repo)
		failRollback.Store(true)
		// Rows are outstanding when the rollback fails.
		err := p.repo.immediateTx(ctx, func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (7)"); err != nil {
				return err
			}
			return errors.New("body failed")
		})
		if err == nil {
			t.Fatal("expected the body error")
		}
		failRollback.Store(false)
		if disposals.Load() == 0 {
			t.Fatal("failed rollback did not dispose of the connection")
		}
		if heldAtDisposal.Load() != 0 {
			t.Fatal("the turn was still held when the driver disposed of the connection")
		}
		q := p.repo.queue.Load()
		progress(t, p.repo)
		progress(t, p.repo)
		q.mu.Lock()
		held, n := q.held, len(q.waiters)
		q.mu.Unlock()
		if held || n != 0 {
			t.Fatalf("queue state after release: held=%v waiters=%d (turn leaked or duplicated)", held, n)
		}
	})

	t.Run("admission deadline covers the connection checkout", func(t *testing.T) {
		old := immediateTxAdmissionTimeout
		immediateTxAdmissionTimeout = 150 * time.Millisecond
		defer func() { immediateTxAdmissionTimeout = old }()
		path := newWritesFile(t)
		p := openCountedPool(t, path, 1, 0, nil)
		queueOf(t, p.repo)
		// Another holder of the pool's only connection stalls db.Conn, with
		// the queue itself free.
		held, err := p.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		errc := make(chan error, 1)
		go func() { errc <- p.repo.immediateTx(ctx, func(*sql.Conn) error { return nil }) }()
		select {
		case err = <-errc:
		case <-time.After(3 * time.Second):
			held.Close() // unblock the stuck call so the test can end
			t.Fatal("db.Conn is not bounded by the admission deadline (GYST-207 B3)")
		}
		if !errors.Is(err, ErrWriteQueueTimeout) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("timeout took %v", d)
		}
		held.Close()
		progress(t, p.repo)
	})

	t.Run("two in-memory repositories do not share a queue", func(t *testing.T) {
		mk := func() *Repository {
			d, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			d.SetMaxOpenConns(1)
			t.Cleanup(func() { d.Close() })
			return New(d)
		}
		a, b := mk(), mk()
		qa, qb := queueOf(t, a), queueOf(t, b)
		if qa == qb {
			t.Fatal("empty file names share a queue")
		}
		// A stuck body in one must not block the other.
		hold, in := make(chan struct{}), make(chan struct{})
		go func() { _ = a.immediateTx(ctx, func(*sql.Conn) error { close(in); <-hold; return nil }) }()
		<-in
		c, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		if err := b.immediateTx(c, func(*sql.Conn) error { return nil }); err != nil {
			t.Fatalf("independent repository blocked: %v", err)
		}
		close(hold)
	})

	t.Run("reentry on the same database is refused", func(t *testing.T) {
		path := newWritesFile(t)
		p := openCountedPool(t, path, 2, 0, nil)
		queueOf(t, p.repo)
		var inner error
		immediateTxBodyHook = func(c context.Context) {
			inner = p.repo.immediateTx(c, func(*sql.Conn) error { return nil })
		}
		defer func() { immediateTxBodyHook = nil }()
		if err := p.repo.immediateTx(ctx, func(*sql.Conn) error { return nil }); err != nil {
			t.Fatal(err)
		}
		immediateTxBodyHook = nil
		if !errors.Is(inner, ErrNestedImmediateTx) {
			t.Fatalf("got %v", inner)
		}
		progress(t, p.repo)
	})
}

func TestFirstImmediateWriteEnrollsBeforePoolCheckout(t *testing.T) {
	path := newWritesFile(t)
	first := openCountedPool(t, path, 1, 0, nil)
	second := openCountedPool(t, path, 1, 0, nil)
	q := first.repo.queue.Load()
	if q == nil || q != second.repo.queue.Load() {
		t.Fatal("repositories must share their queue before either has written")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	held, err := first.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	order := make(chan int, 2)
	done := make(chan error, 2)
	run := func(r *Repository, n int) {
		done <- r.immediateTx(ctx, func(*sql.Conn) error {
			order <- n
			return nil
		})
	}
	go run(first.repo, 1)
	waitFor(t, "first turn before pool checkout", func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.held
	})
	go run(second.repo, 2)
	waitFor(t, "second writer queued behind first", func() bool { return q.length() == 1 })
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if a, b := <-order, <-order; a != 1 || b != 2 {
		t.Fatalf("write order = %d, %d; want 1, 2", a, b)
	}
}

func TestImmediateWriteRecoversAfterIdentityLookupFailure(t *testing.T) {
	for _, failure := range []string{"checkout", "metadata"} {
		t.Run(failure, func(t *testing.T) {
			path := newWritesFile(t)
			shared := openCountedPool(t, path, 1, 0, nil)
			unavailable := true
			injected := 0
			fail := func() error {
				if unavailable {
					injected++
					return errors.New("synthetic identity lookup failure")
				}
				return nil
			}
			connector := countingConnector{dsn: fileDSN(path), connects: new(atomic.Int32), begins: new(atomic.Int32)}
			if failure == "checkout" {
				connector.connectErr = fail
			} else {
				connector.queryErr = func(query string) error {
					if strings.Contains(query, "pragma_database_list") {
						return fail()
					}
					return nil
				}
			}
			database := sql.OpenDB(connector)
			t.Cleanup(func() { database.Close() })
			database.SetMaxOpenConns(1)
			r := New(database)
			if injected != 1 || r.queue.Load() != nil {
				t.Fatalf("expected one failed eager lookup without a cached queue; got %d", injected)
			}
			ctx := context.Background()
			write := func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (7)")
				return err
			}
			if err := r.immediateTx(ctx, write); err == nil || injected != 2 || countWrites(t, shared.db) != 0 {
				t.Fatalf("still-unavailable write returned %v after %d injected failures", err, injected)
			}
			unavailable = false
			if err := r.immediateTx(ctx, write); err != nil {
				t.Fatal(err)
			}
			if r.queue.Load() != shared.repo.queue.Load() || countWrites(t, shared.db) != 1 {
				t.Fatal("recovery must use the shared FIFO and persist exactly one write")
			}
		})
	}
}
