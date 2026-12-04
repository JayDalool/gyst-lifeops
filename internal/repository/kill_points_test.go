package repository

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-207 TEST 6 (kill points): a process that dies at each point of a write
// must leave a database that opens, passes integrity_check, holds no write
// lock, and keeps only the rows whose COMMIT completed. The child is this test
// binary re-run with GYST_KILL_POINT set; it exits with status 3 at the point.
// Fictional data only.

const killExit = 3

func TestKillPointChild(t *testing.T) {
	point := os.Getenv("GYST_KILL_POINT")
	if point == "" {
		t.Skip("child process only")
	}
	database, err := db.Open(os.Getenv("GYST_KILL_DB"))
	if err != nil {
		os.Exit(1)
	}
	database.SetMaxOpenConns(1)
	repo := New(database)
	insert := func(conn *sql.Conn, key string) error {
		_, err := conn.ExecContext(context.Background(), "INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at) VALUES ('2026-12-04', 'lunch', 'manual', ?, '2026-12-04T15:00:00.000000000Z')", key)
		return err
	}
	const key = "00000000000000000000000000000007"
	switch point {
	case "before_body":
		immediateTxBodyHook = func(context.Context) { os.Exit(killExit) }
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error { return insert(conn, key) })
	case "after_insert":
		_ = repo.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if err := insert(conn, key); err != nil {
				return err
			}
			os.Exit(killExit) // dies before COMMIT
			return nil
		})
	case "after_commit":
		if err := repo.immediateTx(context.Background(), func(conn *sql.Conn) error { return insert(conn, key) }); err != nil {
			os.Exit(1)
		}
		os.Exit(killExit) // dies after COMMIT returned
	}
	os.Exit(1)
}

func TestKillPoints(t *testing.T) {
	for _, tc := range []struct {
		point string
		rows  int
	}{{"before_body", 0}, {"after_insert", 0}, {"after_commit", 1}} {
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
			if !(errors.As(err, &ee) && ee.ExitCode() == killExit) {
				t.Fatalf("child did not die at %s: %v\n%s", tc.point, err, out)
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
			r := New(reopened)
			lockIsFree(t, r)
		})
	}
}
