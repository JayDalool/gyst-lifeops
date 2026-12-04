package repository

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
)

// GYST-207 c2 (callers): AddDiaryItem and the camera save both write through
// CreateMealWithItems, one immediateTx. These tests cancel or panic inside that
// transaction, using immediateTxBodyHook, and then check the lock and the data.

func callerRepo(t *testing.T) (*Repository, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "caller.db")
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	return New(database), path
}

func callerMeal(key string) (DiaryMealInsert, []DiaryItemInsert) {
	return DiaryMealInsert{LocalDate: "2026-12-04", MealSlot: "lunch", CreatedVia: "manual", IdempotencyKey: key,
			CreatedAt: "2026-12-04T15:00:00.000000000Z"},
		[]DiaryItemInsert{{Name: "Test oats", Unit: "g", Amount: 10, Grams: callerGrams(), QuantityProvenance: "user_confirmed", NutritionProv: "user"}}
}

// lockIsFree: a second connection starts an immediate transaction at once.
func lockIsFree(t *testing.T, r *Repository) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := r.db.Conn(ctx)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("write lock held after the failed transaction: %v", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("rollback of the probe: %v", err)
	}
}

// nextWritePersists writes through the pool and reads it back after reopening.
func nextWritePersists(t *testing.T, r *Repository, path, key string) {
	t.Helper()
	m, items := callerMeal(key)
	if _, _, created, err := r.CreateMealWithItems(context.Background(), m, items); err != nil || !created {
		t.Fatalf("next write: created %v, err %v", created, err)
	}
	reopened, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var n int
	if err := reopened.QueryRow("SELECT count(*) FROM nutrition_meals WHERE idempotency_key = ?", key).Scan(&n); err != nil || n != 1 {
		t.Fatalf("next write not persisted after reopen: %d, %v", n, err)
	}
}

func TestCallerCancelInsideTransactionLeavesNoLock(t *testing.T) {
	r, path := callerRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	immediateTxBodyHook = func(context.Context) { cancel() }
	defer func() { immediateTxBodyHook = nil }()
	m, items := callerMeal("00000000000000000000000000000001")
	_, _, _, err := r.CreateMealWithItems(ctx, m, items)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	immediateTxBodyHook = nil
	lockIsFree(t, r)
	nextWritePersists(t, r, path, "00000000000000000000000000000002")
}

func TestCallerPanicInsideTransactionLeavesNoLock(t *testing.T) {
	r, path := callerRepo(t)
	immediateTxBodyHook = func(context.Context) { panic("boom") }
	defer func() { immediateTxBodyHook = nil }()
	func() {
		defer func() {
			if rec := recover(); rec != "boom" {
				t.Fatalf("panic value %v, want boom", rec)
			}
		}()
		m, items := callerMeal("00000000000000000000000000000003")
		_, _, _, _ = r.CreateMealWithItems(context.Background(), m, items)
	}()
	immediateTxBodyHook = nil
	lockIsFree(t, r)
	nextWritePersists(t, r, path, "00000000000000000000000000000004")
}

func callerGrams() *float64 { g := 10.0; return &g }
