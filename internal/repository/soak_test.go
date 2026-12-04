package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-207 TEST 5 (soak). Opt-in: runs only with GYST_SOAK=1, so the normal
// suite stays fast. Many writers, some cancelled mid-body, some panicking:
// every call returns, the number of committed rows equals the number of calls
// that reported success, and the write lock is free at the end. Fictional data.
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
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(4)
	repo := New(database)

	const writers, perWriter = 8, 150
	var committed atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				n := w*perWriter + i
				key := fmt.Sprintf("%032x", n+1)
				ctx, cancel := context.WithCancel(context.Background())
				mode := n % 10
				func() {
					defer cancel()
					defer func() { _ = recover() }() // the panicking writers
					err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
						if _, err := conn.ExecContext(ctx, "INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at) VALUES ('2026-12-04', 'lunch', 'manual', ?, '2026-12-04T15:00:00.000000000Z')", key); err != nil {
							return err
						}
						switch mode {
						case 0:
							cancel()
						case 1:
							panic("soak panic")
						}
						return nil
					})
					if err == nil {
						committed.Add(1)
					} else if !errors.Is(err, context.Canceled) {
						t.Errorf("unexpected error: %v", err)
					}
				}()
			}
		}(w)
	}
	wg.Wait()
	var rows int
	if err := database.QueryRow("SELECT count(*) FROM nutrition_meals").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if int64(rows) != committed.Load() {
		t.Fatalf("committed %d, rows %d", committed.Load(), rows)
	}
	t.Logf("soak: %d writes, %d committed, %d rows", writers*perWriter, committed.Load(), rows)
	lockIsFree(t, repo)
}
