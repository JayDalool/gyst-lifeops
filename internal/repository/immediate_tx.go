package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
)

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
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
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
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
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
	// A caller who cancelled during BEGIN gets the cancel before the body runs.
	if err := ctx.Err(); err != nil {
		return err
	}
	if immediateTxBodyHook != nil {
		immediateTxBodyHook(ctx)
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
