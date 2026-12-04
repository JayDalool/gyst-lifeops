package services

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"modernc.org/sqlite"
)

// GYST-207 TEST 4 (services): the caller's context ends during COMMIT. The
// write must be reported as created, with one meal and one audit row.
// The services package cannot reach the repository's unexported test hook, so
// this wraps the driver: it cancels the caller's context after COMMIT succeeds.
// Fictional data only.

type commitCancelConnector struct {
	dsn    string
	cancel *func()
}

func (c commitCancelConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c commitCancelConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return commitCancelConn{Conn: conn, cancel: c.cancel}, nil
}

type commitCancelConn struct {
	driver.Conn
	cancel *func()
}

func (c commitCancelConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
	if q == "COMMIT" && err == nil && *c.cancel != nil {
		(*c.cancel)()
		*c.cancel = nil // fire once, on the diary write's COMMIT
	}
	return res, err
}

func TestDiaryWriteCancelledDuringCommitKeepsMealAndAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commit.db")
	setup, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(setup, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	setup.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var armed func() = nil
	database := sql.OpenDB(commitCancelConnector{dsn: path, cancel: &armed})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	s := New(repository.New(database))
	s.Now = func() time.Time { return time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC) }

	kcal := 250.0
	food := catalogueFood(t, s, "commit-oats", "Test oats", &kcal, nil, nil)
	armed = cancel // the setup COMMIT above did not arm it
	res, err := s.AddDiaryItem(ctx, DiaryActor{}, models.NewDiaryItem{
		IdempotencyKey: newKey(), MealSlot: "breakfast", FoodID: food.ID, Unit: "g", Amount: 50,
	})
	if err != nil {
		t.Fatalf("commit landed, want no error: %v", err)
	}
	if !res.Created {
		t.Fatal("commit landed, want Created")
	}
	var meals, audits int
	if err := database.QueryRow("SELECT count(*) FROM nutrition_meals").Scan(&meals); err != nil || meals != 1 {
		t.Fatalf("meal rows: %d, %v", meals, err)
	}
	if err := database.QueryRow("SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit rows after a cancel during COMMIT: %d, %v", audits, err)
	}
}
