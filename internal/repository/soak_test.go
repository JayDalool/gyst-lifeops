package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"lifeops-tracker/internal/db"
	"modernc.org/sqlite"
)

// GYST-207 TEST 5 (soak). Opt-in: runs only with GYST_SOAK=1. Each writer has
// its own pool with a driver hook, so a cancel can be aimed at its own write:
// at BEGIN, in the body, during COMMIT (the COMMIT lands, the driver call
// reports the caller's error), or a panic. Invariants: every call returns, the
// committed rows equal the calls that reported success, and the write lock is
// free at the end. This file has no helpers from other test files, so it also
// runs on master (the red run). Fictional data only.

type soakConn struct {
	driver.Conn
	cancel *func()
	mode   *int // per-writer, set by the writer before each call
}

func (c soakConn) ExecContext(ctx context.Context, q string, a []driver.NamedValue) (driver.Result, error) {
	switch {
	case q == "BEGIN IMMEDIATE" && *c.mode == 0:
		(*c.cancel)()
	case q == "COMMIT" && *c.mode == 3:
		res, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
		if err == nil {
			(*c.cancel)()
			return res, ctx.Err() // the COMMIT landed; report what the driver call saw
		}
		return res, err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, a)
}

type soakConnector struct {
	dsn    string
	cancel *func()
	mode   *int
}

func (c soakConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c soakConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	if _, err := conn.(driver.ExecerContext).ExecContext(ctx, "PRAGMA busy_timeout = 5000", nil); err != nil {
		conn.Close()
		return nil, err
	}
	return soakConn{Conn: conn, cancel: c.cancel, mode: c.mode}, nil
}

func TestSoakImmediateTx(t *testing.T) {
	if os.Getenv("GYST_SOAK") != "1" {
		t.Skip("set GYST_SOAK=1 to run the soak")
	}
	path := filepath.Join(t.TempDir(), "soak.db")
	setup, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(setup, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	setup.Close()

	const writers, perWriter = 4, 5000 // 20,000 rounds, the plan spec
	var committed, unexpected atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			var cancel func()
			var mode int
			database := sql.OpenDB(soakConnector{dsn: path, cancel: &cancel, mode: &mode})
			defer database.Close()
			database.SetMaxOpenConns(1)
			repo := New(database)
			for i := 0; i < perWriter; i++ {
				n := w*perWriter + i
				key := fmt.Sprintf("%032x", n+1)
				ctx, c := context.WithCancel(context.Background())
				cancel = c
				mode = n % 5 // 0 cancel at BEGIN, 1 panic, 2 cancel in body, 3 cancel during COMMIT, 4 plain
				func() {
					defer c()
					defer func() { _ = recover() }()
					err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
						if _, err := conn.ExecContext(context.Background(), "INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at) VALUES ('2026-12-04', 'lunch', 'manual', ?, '2026-12-04T15:00:00.000000000Z')", key); err != nil {
							return err
						}
						switch mode {
						case 1:
							panic("soak panic")
						case 2:
							c()
						}
						return nil
					})
					switch {
					case err == nil:
						committed.Add(1)
					case errors.Is(err, context.Canceled):
					default:
						unexpected.Add(1)
						t.Errorf("unexpected error: %v", err)
					}
				}()
			}
		}(w)
	}
	wg.Wait()

	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var rows int
	if err := database.QueryRow("SELECT count(*) FROM nutrition_meals").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if int64(rows) != committed.Load() {
		t.Fatalf("committed %d, rows %d", committed.Load(), rows)
	}
	t.Logf("soak: %d writes, %d committed, %d rows, %d unexpected errors", writers*perWriter, committed.Load(), rows, unexpected.Load())
	database.SetMaxOpenConns(1)
	lockFreeDB(t, database)
}

func lockFreeDB(t *testing.T, database *sql.DB) {
	t.Helper()
	conn, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("write lock held after the soak: %v", err)
	}
	conn.ExecContext(context.Background(), "ROLLBACK")
}
