package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"sync"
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

func TestImmediateTxWaitUnderLoad(t *testing.T) {
	for _, delays := range [][]time.Duration{
		{20, 20, 20, 20, 20, 20, 20, 20, 20, 20},
		{200},
		{20, 20, 20, 20, 20, 20, 20, 20, 20, 20, 200},
	} {
		repo := testRepository(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var writers sync.WaitGroup
		started := make(chan struct{})
		for i, delay := range delays {
			writers.Add(1)
			go func(i int, delay time.Duration) {
				defer writers.Done()
				err := repo.immediateTx(ctx, func(*sql.Conn) error {
					if i == 0 {
						close(started)
					}
					time.Sleep(delay * time.Millisecond)
					return nil
				})
				if err != nil {
					t.Errorf("writer %d: %v", i, err)
				}
			}(i, delay)
		}
		select {
		case <-started:
		case <-ctx.Done():
			t.Error("load did not start")
		}
		waitCtx, stopWaiting := context.WithTimeout(ctx, time.Second)
		start := time.Now()
		err := repo.immediateTx(waitCtx, func(*sql.Conn) error {
			return waitCtx.Err()
		})
		t.Logf("critical writer waited %s with %d competing writers", time.Since(start), len(delays))
		if err != nil {
			t.Errorf("critical writer: %v", err)
		}
		stopWaiting()
		writers.Wait()
		cancel()
	}
}

func TestImmediateTxWithLargeWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	database, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	if _, err := database.Exec("CREATE TABLE payload (data BLOB); CREATE TABLE writes (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	repo := New(database)
	if err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
		for i := 0; i < 100; i++ {
			if _, err := conn.ExecContext(ctx, "INSERT INTO payload VALUES (zeroblob(1048576))"); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() < 100*1024*1024 {
		t.Fatalf("WAL is only %d bytes", info.Size())
	}
	for i := 0; i < 1000; i++ {
		if _, err := database.Exec("INSERT INTO writes VALUES (?)", i); err != nil {
			t.Fatalf("ordinary write %d: %v", i, err)
		}
	}
	var count int
	if err := database.QueryRow("SELECT count(*) FROM writes").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1000 {
		t.Fatalf("found %d ordinary writes, want 1000", count)
	}
	t.Logf("completed %d ordinary writes with a %d-byte WAL", count, info.Size())
}
