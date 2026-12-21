package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
)

// immediateTxAdmissionTimeout bounds queue wait plus connection checkout
// (GYST-207 B3). It is separate from the 5 s SQLite busy bound for BEGIN.
// A var so the tests can shorten it; nothing else changes it.
var immediateTxAdmissionTimeout = 10 * time.Second

// ErrWriteQueueTimeout: the caller waited the whole admission deadline for its
// turn or a pooled connection. It wraps context.DeadlineExceeded.
var ErrWriteQueueTimeout = fmt.Errorf("write queue: %w", context.DeadlineExceeded)

// SlowTxLimit is how long one write transaction may hold the lock before it
// is logged (GYST-200 J2-3).
const SlowTxLimit = 200 * time.Millisecond

// ErrNestedImmediateTx: the body asked for a second immediate transaction on
// the same database while holding the first one, which would wait on itself.
var ErrNestedImmediateTx = errors.New("nested immediate transaction on the same database")

// writeQueues is shared by every Repository and pool that opens the same
// canonical database file (GYST-199 A1 c8, GYST-200 J1 C8).
var writeQueues = struct {
	sync.Mutex
	byFile map[string]*writeQueue
}{byFile: map[string]*writeQueue{}}

// txHeldKey marks a context as belonging to a body that holds the turn. Only
// the test seam hands such a context out; the check is a guard for any future
// body that is given one (GYST-207 reentry rule).
type txHeldKey struct{}

// Temporary and in-memory databases get a queue per repository.
func resolveAdmissionQueue(ctx context.Context, database *sql.DB) (*writeQueue, error) {
	conn, err := database.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var file string
	err = conn.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file)
	conn.Close()
	if err != nil {
		return nil, err
	}
	var q *writeQueue
	if file == "" {
		q = newWriteQueue()
	} else {
		key := file
		if abs, err := filepath.Abs(file); err == nil {
			key = abs
		}
		if real, err := filepath.EvalSymlinks(key); err == nil {
			key = real
		}
		writeQueues.Lock()
		if q = writeQueues.byFile[key]; q == nil {
			q = newWriteQueue()
			writeQueues.byFile[key] = q
		}
		writeQueues.Unlock()
	}
	return q, nil
}

// admissionQueue usually returns the identity resolved during construction.
// If that lookup failed, one caller retries under its admission deadline.
// FIFO ordering starts at enrollment once the file identity is known.
func (r *Repository) admissionQueue(ctx context.Context) (*writeQueue, error) {
	if q := r.queue.Load(); q != nil {
		return q, nil
	}
	if r.db == nil {
		return nil, errors.New("write queue requires a database")
	}
	select {
	case r.resolve <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.resolve }()
	if q := r.queue.Load(); q != nil {
		return q, nil
	}
	q, err := resolveAdmissionQueue(ctx, r.db)
	if err != nil {
		return nil, fmt.Errorf("resolve write queue: %w", err)
	}
	r.queue.Store(q)
	return q, nil
}

// immediateTxBodyHook is a test seam, nil in production. The repository's
// caller tests set it to cancel the caller's context or panic once the
// transaction has started, so the cleanup is tested mid-transaction. It is
// unexported on purpose: nothing outside this package may change the
// transaction's behaviour.
var immediateTxBodyHook func(ctx context.Context)

// immediateTx runs fn inside BEGIN IMMEDIATE on one connection, so a
// read-then-write sequence can't lose a lock upgrade to another writer.
// BEGIN, COMMIT and ROLLBACK run on a context that cannot end: a cancel that
// lands inside the driver would leave the write lock held by a pooled
// connection. BEGIN is bounded by the busy timeout instead.
func (r *Repository) immediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	// One deadline covers identity recovery, queue wait and db.Conn.
	admitCtx, stopAdmit := context.WithTimeout(ctx, immediateTxAdmissionTimeout)
	defer stopAdmit()
	// The caller's own cancel wins over our timeout in what is reported.
	admitErr := func(err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return ErrWriteQueueTimeout
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	queue, err := r.admissionQueue(admitCtx)
	if err != nil {
		return admitErr(err)
	}
	// A body that holds the turn and asks for another would wait on itself.
	if ctx.Value(txHeldKey{}) == queue {
		return ErrNestedImmediateTx
	}
	// Enroll before db.Conn: a second pool for the same file must not get
	// ahead of the queue by checking out a connection first.
	if err := queue.acquire(admitCtx); err != nil {
		return admitErr(err)
	}
	// Released exactly once: here on the normal path (after the connection is
	// back and the transaction is closed), or earlier inside Raw when a failed
	// ROLLBACK drops the connection.
	release := sync.OnceFunc(queue.release)
	defer release()

	conn, err := r.db.Conn(admitCtx)
	if err != nil {
		return admitErr(err)
	}
	defer conn.Close()

	// Any exit that is not a clean COMMIT (error, panic, Goexit) rolls back.
	// Without a confirmed rollback the connection is dropped, so the pool
	// cannot hand out an open transaction.
	cleanupCtx := context.WithoutCancel(ctx)
	committed := false
	defer func() {
		if committed {
			return
		}
		if _, err := conn.ExecContext(cleanupCtx, "ROLLBACK"); err != nil {
			// GYST-207 B1: give the turn back before the driver disposes of the
			// connection, so a stuck disposal cannot strand the queue.
			_ = conn.Raw(func(any) error {
				release()
				return driver.ErrBadConn
			})
		}
	}()

	if _, err := conn.ExecContext(cleanupCtx, "BEGIN IMMEDIATE"); err != nil {
		// A caller who cancelled while BEGIN waited for the lock gets his cancel,
		// not the busy error that followed it.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return err
	}
	// GYST-200 GATE J2-3: the write lock is held from here to the end. A
	// transaction over the slow limit is logged (fixed text and a count, never
	// SQL), because the 60 s claim bound holds only while the steady writers
	// stay short. Runs on every exit, so a rolled-back long one is seen too.
	held := clock.System().Now()
	defer func() {
		if d := time.Since(held); d > SlowTxLimit {
			slog.Warn("slow write transaction", "event", "db.slow_tx", "ms", d.Milliseconds())
		}
	}()
	// A caller who cancelled during BEGIN gets the cancel before the body runs.
	if err := ctx.Err(); err != nil {
		return err
	}
	if immediateTxBodyHook != nil {
		immediateTxBodyHook(context.WithValue(ctx, txHeldKey{}, queue))
	}
	if err := fn(conn); err != nil {
		return err
	}
	// A caller who cancelled before COMMIT gets the cancel and a rollback.
	if err := ctx.Err(); err != nil {
		return err
	}
	// Once COMMIT starts, SQLite's result is reported even if the caller cancels.
	if _, err := conn.ExecContext(cleanupCtx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}
