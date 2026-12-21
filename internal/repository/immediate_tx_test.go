package repository

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// Wrap SQLite to reproduce the cancellation window without relying on timing.
type immediateTestConnector struct {
	dsn  string
	exec func(context.Context, driver.ExecerContext, string, []driver.NamedValue) (driver.Result, error)
}

func (c immediateTestConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c immediateTestConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return immediateTestConn{Conn: conn, exec: c.exec}, nil
}

type immediateTestConn struct {
	driver.Conn
	exec func(context.Context, driver.ExecerContext, string, []driver.NamedValue) (driver.Result, error)
}

func (c immediateTestConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.exec(ctx, c.Conn.(driver.ExecerContext), query, args)
}

func TestImmediateTxCancellation(t *testing.T) {
	for _, statement := range []string{"BEGIN IMMEDIATE", "failed COMMIT", "COMMIT"} {
		t.Run(statement, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			injected := false
			database := sql.OpenDB(immediateTestConnector{
				dsn: filepath.Join(t.TempDir(), "test.db"),
				exec: func(execCtx context.Context, exec driver.ExecerContext, query string, args []driver.NamedValue) (driver.Result, error) {
					if injected || (query != statement && !(query == "COMMIT" && statement == "failed COMMIT")) {
						return exec.ExecContext(execCtx, query, args)
					}
					injected = true
					if statement == "failed COMMIT" {
						cancel()
						return nil, context.Canceled
					}
					result, err := exec.ExecContext(execCtx, query, args)
					if err != nil {
						return nil, err
					}
					cancel()
					if statement == "BEGIN IMMEDIATE" {
						return nil, context.Canceled
					}
					return result, execCtx.Err()
				},
			})
			defer database.Close()
			database.SetMaxOpenConns(1)
			if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			repo := New(database)
			err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (1)")
				return err
			})
			wantRows := 0
			if statement == "COMMIT" {
				wantRows = 1
				if err != nil {
					t.Fatalf("successful commit returned %v", err)
				}
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}
			if !injected {
				t.Fatal("cancellation was not injected")
			}
			reuseCtx, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			if err := repo.immediateTx(reuseCtx, func(conn *sql.Conn) error {
				var count int
				if err := conn.QueryRowContext(reuseCtx, "SELECT count(*) FROM writes").Scan(&count); err != nil {
					return err
				}
				if count != wantRows {
					t.Errorf("found %d rows, want %d", count, wantRows)
				}
				return nil
			}); err != nil {
				t.Fatalf("next transaction failed: %v", err)
			}
		})
	}
}

// A cancel that lands while the body runs rolls the body back and returns the
// caller's ctx.Err(); nothing is committed and the write lock is released.
func TestImmediateTxCancelDuringBodyRollsBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	database := sql.OpenDB(immediateTestConnector{
		dsn: filepath.Join(t.TempDir(), "test.db"),
		exec: func(execCtx context.Context, exec driver.ExecerContext, query string, args []driver.NamedValue) (driver.Result, error) {
			return exec.ExecContext(execCtx, query, args)
		},
	})
	defer database.Close()
	database.SetMaxOpenConns(2)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	repo := New(database)
	err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (1)"); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	var n int
	if err := database.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after cancelled body: %d, %v", n, err)
	}
	// The lock is free: a second immediate write on another connection commits.
	if err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (2)")
		return err
	}); err != nil {
		t.Fatalf("write after rollback: %v", err)
	}
}

// passthroughConnector wraps the real driver and lets a test watch or change
// each statement that immediateTx sends.
func passthroughConnector(t *testing.T, hook func(context.Context, driver.ExecerContext, string, []driver.NamedValue) (driver.Result, error)) *sql.DB {
	t.Helper()
	database := sql.OpenDB(immediateTestConnector{
		dsn:  filepath.Join(t.TempDir(), "test.db"),
		exec: hook,
	})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	return database
}

// lockFree proves the single connection is outside any transaction and the
// write lock is free: the next immediate write must commit.
func lockFree(t *testing.T, repo *Repository) {
	t.Helper()
	if err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (99)")
		return err
	}); err != nil {
		t.Fatalf("pool connection left open or lock held: %v", err)
	}
}

// A body that panics rolls back, and the panic reaches the caller unchanged.
func TestImmediateTxBodyPanicRollsBack(t *testing.T) {
	database := passthroughConnector(t, func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		return exec.ExecContext(ctx, q, a)
	})
	repo := New(database)
	func() {
		defer func() {
			if r := recover(); r != "boom" {
				t.Fatalf("panic value %v, want boom", r)
			}
		}()
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (1)"); err != nil {
				return err
			}
			panic("boom")
		})
	}()
	lockFree(t, repo)
	var n int
	if err := database.QueryRow("SELECT count(*) FROM writes WHERE id = 1").Scan(&n); err != nil || n != 0 {
		t.Fatalf("panicked body's row kept: %d, %v", n, err)
	}
}

// runtime.Goexit in the body is a non-clean exit: it rolls back too.
func TestImmediateTxBodyGoexitRollsBack(t *testing.T) {
	database := passthroughConnector(t, func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		return exec.ExecContext(ctx, q, a)
	})
	repo := New(database)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (1)"); err != nil {
				return err
			}
			runtime.Goexit()
			return nil
		})
	}()
	<-done
	lockFree(t, repo)
	var n int
	if err := database.QueryRow("SELECT count(*) FROM writes WHERE id = 1").Scan(&n); err != nil || n != 0 {
		t.Fatalf("goexit body's row kept: %d, %v", n, err)
	}
}

// A ROLLBACK that fails drops the connection, so the pool cannot hand out a
// connection that is still inside the failed transaction.
func TestImmediateTxFailedRollbackDropsConnection(t *testing.T) {
	failRollback := true
	var closed atomic.Int32
	database := sql.OpenDB(closeCountingConnector{
		immediateTestConnector: immediateTestConnector{
			dsn: filepath.Join(t.TempDir(), "test.db"),
			exec: func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
				if q == "ROLLBACK" && failRollback {
					failRollback = false
					return nil, errors.New("rollback refused")
				}
				return exec.ExecContext(ctx, q, a)
			},
		},
		closed: &closed,
	})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	repo := New(database)
	wantErr := errors.New("body failed")
	err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (1)"); err != nil {
			return err
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("body error replaced: %v", err)
	}
	// The connection whose rollback failed was closed at the driver, not pooled.
	if n := closed.Load(); n < 1 {
		t.Fatalf("driver connection not closed after failed rollback (closes=%d)", n)
	}
	// The next write runs on a fresh connection and commits.
	lockFree(t, repo)
}

// A clean rollback keeps the connection: the pool stays at one connection.
func TestImmediateTxCleanRollbackKeepsPool(t *testing.T) {
	database := passthroughConnector(t, func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		return exec.ExecContext(ctx, q, a)
	})
	repo := New(database)
	_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error { return errors.New("body failed") })
	if open := database.Stats().OpenConnections; open != 1 {
		t.Fatalf("open connections after clean rollback = %d, want 1", open)
	}
}

// BEGIN, COMMIT and ROLLBACK run on a context that cannot end; the body gets
// the caller's context.
func TestImmediateTxStatementContexts(t *testing.T) {
	var doneNil = map[string]bool{}
	database := passthroughConnector(t, func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		if q == "BEGIN IMMEDIATE" || q == "COMMIT" || q == "ROLLBACK" {
			doneNil[q] = ctx.Done() == nil
		}
		return exec.ExecContext(ctx, q, a)
	})
	repo := New(database)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = repo.immediateTx(ctx, func(conn *sql.Conn) error {
		if ctx.Done() == nil {
			t.Error("caller context lost its Done channel")
		}
		return nil
	})
	for _, q := range []string{"BEGIN IMMEDIATE", "COMMIT"} {
		if !doneNil[q] {
			t.Errorf("%s ran on a cancellable context", q)
		}
	}
	doneNil = map[string]bool{}
	_ = repo.immediateTx(ctx, func(conn *sql.Conn) error { return errors.New("body failed") })
	if !doneNil["ROLLBACK"] {
		t.Error("ROLLBACK ran on a cancellable context")
	}
}

// A cancel during BEGIN returns context.Canceled, not the busy error that
// BEGIN reports after its wait.
func TestImmediateTxCancelDuringBeginReturnsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	database := passthroughConnector(t, func(execCtx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		if q == "BEGIN IMMEDIATE" {
			cancel()
			return nil, errors.New("database is locked")
		}
		return exec.ExecContext(execCtx, q, a)
	})
	repo := New(database)
	err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
		t.Error("body ran after a cancel during BEGIN")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

// closeCountingConnector counts the driver connections that database/sql closes.
type closeCountingConnector struct {
	immediateTestConnector
	closed *atomic.Int32
}

func (c closeCountingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.immediateTestConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return closeCountingConn{Conn: conn, closed: c.closed}, nil
}

type closeCountingConn struct {
	driver.Conn
	closed *atomic.Int32
}

func (c closeCountingConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

func (c closeCountingConn) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

// A panic in the body with a ROLLBACK that also fails: the panic reaches the
// caller unchanged and the connection is closed, not pooled.
func TestImmediateTxPanicWithFailedRollbackDropsConnection(t *testing.T) {
	failRollback := true
	var closed atomic.Int32
	database := sql.OpenDB(closeCountingConnector{
		immediateTestConnector: immediateTestConnector{
			dsn: filepath.Join(t.TempDir(), "test.db"),
			exec: func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
				if q == "ROLLBACK" && failRollback {
					failRollback = false
					return nil, errors.New("rollback refused")
				}
				return exec.ExecContext(ctx, q, a)
			},
		},
		closed: &closed,
	})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	repo := New(database)
	func() {
		defer func() {
			if rec := recover(); rec != "boom" {
				t.Fatalf("panic value %v, want boom", rec)
			}
		}()
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error { panic("boom") })
	}()
	if n := closed.Load(); n < 1 {
		t.Fatalf("connection not closed after failed rollback on panic (closes=%d)", n)
	}
	lockFree(t, repo)
}

// COMMIT landed but returned an I/O error: the error is returned, the row is
// there, and the write lock is free.
func TestImmediateTxCommitIOErrorReturnsErrorAndFreesLock(t *testing.T) {
	injected := false
	database := sql.OpenDB(immediateTestConnector{
		dsn: filepath.Join(t.TempDir(), "test.db"),
		exec: func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
			res, err := exec.ExecContext(ctx, q, a)
			if q == "COMMIT" && err == nil && !injected {
				injected = true
				return nil, errors.New("disk I/O error")
			}
			return res, err
		},
	})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	repo := New(database)
	err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), "INSERT INTO writes VALUES (1)")
		return err
	})
	if err == nil || err.Error() != "disk I/O error" {
		t.Fatalf("commit error not returned: %v", err)
	}
	var n int
	if err := database.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil || n != 1 {
		t.Fatalf("committed row: %d, %v", n, err)
	}
	lockFree(t, repo)
}

// The caller's context ends mid-body and the ROLLBACK also fails: the caller
// gets context.Canceled, and the connection is closed, not pooled.
func TestImmediateTxCancelWithFailedRollbackDropsConnection(t *testing.T) {
	var closed atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failRollback := true
	database := sql.OpenDB(closeCountingConnector{
		immediateTestConnector: immediateTestConnector{
			dsn: filepath.Join(t.TempDir(), "test.db"),
			exec: func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
				if q == "ROLLBACK" && failRollback {
					failRollback = false
					return nil, errors.New("rollback refused")
				}
				return exec.ExecContext(ctx, q, a)
			},
		},
		closed: &closed,
	})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	repo := New(database)
	err := repo.immediateTx(ctx, func(conn *sql.Conn) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if closed.Load() < 1 {
		t.Fatal("connection not closed after failed rollback on cancel")
	}
	lockFree(t, repo)
}

// A Goexit in the body with a ROLLBACK that also fails: the goroutine exits,
// and the connection is closed, not pooled.
func TestImmediateTxGoexitWithFailedRollbackDropsConnection(t *testing.T) {
	var closed atomic.Int32
	failRollback := true
	database := sql.OpenDB(closeCountingConnector{
		immediateTestConnector: immediateTestConnector{
			dsn: filepath.Join(t.TempDir(), "test.db"),
			exec: func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
				if q == "ROLLBACK" && failRollback {
					failRollback = false
					return nil, errors.New("rollback refused")
				}
				return exec.ExecContext(ctx, q, a)
			},
		},
		closed: &closed,
	})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	repo := New(database)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error { runtime.Goexit(); return nil })
	}()
	<-done
	if closed.Load() < 1 {
		t.Fatal("connection not closed after failed rollback on Goexit")
	}
	lockFree(t, repo)
}

func TestImmediateTxPoolAndPersistenceAfterUncleanExit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		exit         string
		failRollback bool
	}{
		{"panic with failed rollback", "panic", true},
		{"Goexit with failed rollback", "goexit", true},
		{"body error with failed rollback", "body", true},
		{"refused commit with failed rollback", "commit", true},
		{"body error with clean rollback", "body", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			bodyErr := errors.New("body failed")
			commitErr := errors.New("commit refused")
			var closed atomic.Int32
			var commitRefused, rollbackSeen bool
			database := sql.OpenDB(closeCountingConnector{
				immediateTestConnector: immediateTestConnector{
					dsn: path,
					exec: func(ctx context.Context, exec driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
						if q == "COMMIT" && tc.exit == "commit" && !commitRefused {
							commitRefused = true
							return nil, commitErr
						}
						if q == "ROLLBACK" && !rollbackSeen {
							rollbackSeen = true
							if tc.failRollback {
								return nil, errors.New("rollback refused")
							}
						}
						return exec.ExecContext(ctx, q, a)
					},
				},
				closed: &closed,
			})
			t.Cleanup(func() { database.Close() })
			database.SetMaxOpenConns(1)
			if _, err := database.Exec("CREATE TABLE writes (id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			repo := New(database)
			save := func() error {
				return repo.immediateTx(ctx, func(conn *sql.Conn) error {
					if _, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (1)"); err != nil {
						return err
					}
					switch tc.exit {
					case "panic":
						panic(bodyErr)
					case "goexit":
						runtime.Goexit()
					case "body":
						return bodyErr
					}
					return nil
				})
			}
			switch tc.exit {
			case "panic":
				func() {
					defer func() {
						if got := recover(); got != bodyErr {
							t.Fatalf("panic = %v, want %v", got, bodyErr)
						}
					}()
					_ = save()
				}()
			case "goexit":
				done := make(chan struct{})
				var returned bool
				var err error
				go func() {
					defer close(done)
					err = save()
					returned = true
				}()
				select {
				case <-done:
					if returned {
						t.Fatalf("Goexit body returned: %v", err)
					}
				case <-ctx.Done():
					t.Fatal("Goexit did not finish")
				}
			case "body":
				if err := save(); !errors.Is(err, bodyErr) {
					t.Fatalf("got %v, want body error", err)
				}
			case "commit":
				if err := save(); !errors.Is(err, commitErr) || !commitRefused {
					t.Fatalf("got %v, want refused commit", err)
				}
			}
			if !rollbackSeen {
				t.Fatal("transaction did not attempt rollback")
			}
			wantOpen, wantClosed := 1, int32(0)
			if tc.failRollback {
				wantOpen, wantClosed = 0, 1
			}
			stats := database.Stats()
			if stats.OpenConnections != wantOpen || stats.InUse != 0 || closed.Load() != wantClosed {
				t.Fatalf("open=%d in use=%d driver closes=%d; want %d, 0, %d", stats.OpenConnections, stats.InUse, closed.Load(), wantOpen, wantClosed)
			}

			if err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
				_, err := conn.ExecContext(ctx, "INSERT INTO writes VALUES (99)")
				return err
			}); err != nil {
				t.Fatalf("next write could not take the lock: %v", err)
			}
			observer, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close()
			var count, id int
			err = observer.QueryRowContext(ctx, "SELECT count(*), COALESCE(MAX(id), 0) FROM writes").Scan(&count, &id)
			if err != nil || count != 1 || id != 99 {
				t.Fatalf("persisted rows=%d last ID=%d err=%v; want only ID 99", count, id, err)
			}
		})
	}
}

// GYST-200 GATE J2-3: a write transaction that holds the lock over 200 ms is
// logged once with fixed text and a millisecond count; a short one is not.
func TestImmediateTxLogsSlowTransactions(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	repo := newTestRepo(t)
	if err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "db.slow_tx") {
		t.Fatalf("a short transaction was logged: %s", buf.String())
	}
	err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
		time.Sleep(SlowTxLimit + 80*time.Millisecond)
		return errors.New("rolled back")
	})
	if err == nil || strings.Count(buf.String(), "db.slow_tx") != 1 || !strings.Contains(buf.String(), "slow write transaction") {
		t.Fatalf("slow transaction not logged once: %v %q", err, buf.String())
	}
}
