package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-207 TEST 6 (kill points). A child process (this test binary, re-run with
// GYST_KILL_POINT set) dies at one point of a write. The database must then
// open, pass integrity_check, hold no write lock, and keep only the rows whose
// COMMIT completed. Points: before BEGIN, before the body, after an INSERT
// (before COMMIT), before ROLLBACK, after COMMIT, and SIGKILL after an INSERT.
// Fictional data only.

const killExit = 3

func TestKillPointChild(t *testing.T) {
	point := os.Getenv("GYST_KILL_POINT")
	if point == "" {
		t.Skip("child process only")
	}
	path := os.Getenv("GYST_KILL_DB")
	const key = "00000000000000000000000000000007"
	insert := func(conn *sql.Conn) error {
		_, err := conn.ExecContext(context.Background(), "INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at) VALUES ('2026-12-04', 'lunch', 'manual', ?, '2026-12-04T15:00:00.000000000Z')", key)
		return err
	}
	if point == "before_begin" {
		os.Exit(killExit) // never reaches immediateTx
	}
	database := sql.OpenDB(immediateTestConnector{dsn: path, exec: func(ctx context.Context, e driver.ExecerContext, q string, a []driver.NamedValue) (driver.Result, error) {
		if q == "ROLLBACK" && point == "before_rollback" {
			os.Exit(killExit)
		}
		return e.ExecContext(ctx, q, a)
	}})
	defer database.Close()
	database.SetMaxOpenConns(1)
	repo := New(database)
	switch point {
	case "before_body":
		immediateTxBodyHook = func(context.Context) { os.Exit(killExit) }
		_ = repo.immediateTx(context.Background(), insert)
	case "after_insert":
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if err := insert(conn); err != nil {
				return err
			}
			os.Exit(killExit) // dies before COMMIT
			return nil
		})
	case "before_rollback":
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if err := insert(conn); err != nil {
				return err
			}
			return errors.New("body failed") // rollback follows; the child dies in it
		})
	case "after_commit":
		if err := repo.immediateTx(context.Background(), insert); err != nil {
			os.Exit(1)
		}
		os.Exit(killExit) // dies after COMMIT returned
	case "sigkill_after_insert":
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if err := insert(conn); err != nil {
				return err
			}
			return syscall.Kill(os.Getpid(), syscall.SIGKILL) // no defers, no ROLLBACK
		})
	}
	os.Exit(1)
}

func TestKillPoints(t *testing.T) {
	for _, tc := range []struct {
		point  string
		rows   int
		signal bool // SIGKILL rather than os.Exit
	}{
		{"before_begin", 0, false},
		{"before_body", 0, false},
		{"after_insert", 0, false},
		{"before_rollback", 0, false},
		{"after_commit", 1, false},
		{"sigkill_after_insert", 0, true},
	} {
		t.Run(tc.point, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "kill.db")
			setup, err := db.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Migrate(setup, filepath.Join("..", "..", "migrations")); err != nil {
				t.Fatal(err)
			}
			setup.Close()

			cmd := exec.Command(os.Args[0], "-test.run=^TestKillPointChild$")
			cmd.Env = append(os.Environ(), "GYST_KILL_POINT="+tc.point, "GYST_KILL_DB="+path)
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("child did not die at %s: %v\n%s", tc.point, err, out)
			}
			if tc.signal {
				ws, ok := ee.Sys().(syscall.WaitStatus)
				if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
					t.Fatalf("want SIGKILL at %s, got %v", tc.point, ee)
				}
			} else if ee.ExitCode() != killExit {
				t.Fatalf("child did not die at %s: %v\n%s", tc.point, ee, out)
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
			var n int
			if err := reopened.QueryRow("SELECT count(*) FROM nutrition_meals").Scan(&n); err != nil || n != tc.rows {
				t.Fatalf("rows after kill at %s: want %d, got %d (%v)", tc.point, tc.rows, n, err)
			}
			lockIsFree(t, New(reopened))
		})
	}
}
