package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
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
