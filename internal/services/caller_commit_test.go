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

// GYST-207 TEST 4 (services). The caller's context is cancelled through the
// driver, so the race is real: in "commit-race" the COMMIT really runs, then the
// caller cancels and the driver returns the execution context's error, which is
// the caller's on master and nil with the fix. In "cancel-before-commit" the
// cancel lands on the meal INSERT, before COMMIT. Fictional data only.

type commitHook struct {
	cancel context.CancelFunc
	mode   string // "" (off), "commit-race", "cancel-before-commit"
	fired  bool
}

type commitHookConnector struct {
	dsn  string
	hook *commitHook
}

func (c commitHookConnector) Driver() driver.Driver { return &sqlite.Driver{} }

func (c commitHookConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver().Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return commitHookConn{Conn: conn, hook: c.hook}, nil
}

type commitHookConn struct {
	driver.Conn
	hook *commitHook
}

func (c commitHookConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	h := c.hook
	if h.mode == "cancel-before-commit" && !h.fired && len(q) > 6 && q[:6] == "INSERT" {
		h.fired = true
		h.cancel()
		return nil, ctx.Err() // the caller is gone before the write; no driver call runs
	}
	res, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
	if h.mode == "commit-race" && !h.fired && q == "COMMIT" && err == nil {
		h.fired = true
		h.cancel()
		return res, ctx.Err() // the COMMIT landed; report what the driver call saw
	}
	return res, err
}

// hookedService is a service whose connection can cancel the caller mid-write.
// The setup write is done before the hook is armed.
func hookedService(t *testing.T) (*Service, *sql.DB, *commitHook, context.Context) {
	t.Helper()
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
	t.Cleanup(cancel)
	hook := &commitHook{cancel: cancel}
	database := sql.OpenDB(commitHookConnector{dsn: path, hook: hook})
	t.Cleanup(func() { database.Close() })
	database.SetMaxOpenConns(1)
	s := New(repository.New(database))
	s.Now = func() time.Time { return time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC) }
	return s, database, hook, ctx
}

func countRows(t *testing.T, database *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := database.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDiaryCommitRaceKeepsMealAndAudit(t *testing.T) {
	s, database, hook, ctx := hookedService(t)
	kcal := 250.0
	food := catalogueFood(t, s, "race-oats", "Test oats", &kcal, nil, nil)
	hook.mode = "commit-race"
	res, err := s.AddDiaryItem(ctx, DiaryActor{}, models.NewDiaryItem{
		IdempotencyKey: newKey(), MealSlot: "breakfast", FoodID: food.ID, Unit: "g", Amount: 50,
	})
	if err != nil || !res.Created {
		t.Fatalf("the COMMIT landed: want created and no error; got created %v, err %v", res.Created, err)
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meals"); n != 1 {
		t.Fatalf("meals after the race: %d", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate); n != 1 {
		t.Fatalf("audit rows after the race: %d", n)
	}
}

func TestDiaryHealthFoodCommitRaceKeepsMealAndAudit(t *testing.T) {
	s, database, hook, ctx := hookedService(t)
	mine := models.HealthFood{Name: "Test shake", Serving: "1 bottle", Kcal: fp(180), ProteinG: fp(30), Active: true}
	if err := s.Repo.CreateHealthFood(&mine); err != nil {
		t.Fatal(err)
	}
	hook.mode = "commit-race"
	res, err := s.AddDiaryItem(ctx, DiaryActor{}, models.NewDiaryItem{
		IdempotencyKey: newKey(), MealSlot: "snack", HealthFoodID: mine.ID, Unit: "serving", Amount: 1,
	})
	if err != nil || !res.Created {
		t.Fatalf("the COMMIT landed: want created and no error; got created %v, err %v", res.Created, err)
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meals"); n != 1 {
		t.Fatalf("meals after the race: %d", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate); n != 1 {
		t.Fatalf("audit rows after the race: %d", n)
	}
}

// The camera answer: the handler says "Nothing was saved" only on an error from
// this call, so a landed COMMIT must come back with no error.
func TestCameraCommitRaceSavesAndReturnsNoError(t *testing.T) {
	s, database, hook, ctx := hookedService(t)
	hook.mode = "commit-race"
	res, err := s.AddCameraMeal(ctx, DiaryActor{}, CameraMeal{IdempotencyKey: newKey(), MealSlot: "dinner",
		Items: []CameraItem{{Name: "Test stew", Grams: 100, Nutrients: models.Nutrients{Kcal: cp(200)}}}})
	if err != nil || !res.Created {
		t.Fatalf("the COMMIT landed: want created and no error; got created %v, err %v", res.Created, err)
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meals WHERE created_via = 'camera'"); n != 1 {
		t.Fatalf("camera meals after the race: %d", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate); n != 1 {
		t.Fatalf("audit rows after the race: %d", n)
	}
}

func TestCancelBeforeCommitStoresNothing(t *testing.T) {
	s, database, hook, ctx := hookedService(t)
	kcal := 250.0
	food := catalogueFood(t, s, "before-oats", "Test oats", &kcal, nil, nil)
	hook.mode = "cancel-before-commit"
	if _, err := s.AddDiaryItem(ctx, DiaryActor{}, models.NewDiaryItem{
		IdempotencyKey: newKey(), MealSlot: "breakfast", FoodID: food.ID, Unit: "g", Amount: 50,
	}); err == nil {
		t.Fatal("cancelled before COMMIT: want an error")
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meals"); n != 0 {
		t.Fatalf("meals after a cancel before COMMIT: %d", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate); n != 0 {
		t.Fatalf("audit rows after a cancel before COMMIT: %d", n)
	}
}

func TestRepeatKeyWritesNothingMore(t *testing.T) {
	s, database, _, ctx := hookedService(t)
	kcal := 250.0
	food := catalogueFood(t, s, "repeat-oats", "Test oats", &kcal, nil, nil)
	in := models.NewDiaryItem{IdempotencyKey: newKey(), MealSlot: "breakfast", FoodID: food.ID, Unit: "g", Amount: 50}
	if _, err := s.AddDiaryItem(ctx, DiaryActor{}, in); err != nil {
		t.Fatal(err)
	}
	res, err := s.AddDiaryItem(ctx, DiaryActor{}, in)
	if err != nil || res.Created {
		t.Fatalf("repeat key: want no error and Created false; got %v, %+v", err, res)
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meals"); n != 1 {
		t.Fatalf("meals after a repeat key: %d", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate); n != 1 {
		t.Fatalf("audit rows after a repeat key: %d", n)
	}
}

func TestCameraCommitCancellationKeepsItemsAndAuditOnReplay(t *testing.T) {
	s, database, hook, ctx := hookedService(t)
	hook.mode = "commit-race"
	meal := CameraMeal{
		IdempotencyKey: newKey(),
		MealSlot:       "dinner",
		Items:          []CameraItem{{Name: "Test stew", Grams: 100, Nutrients: models.Nutrients{Kcal: cp(200)}}},
	}
	result, err := s.AddCameraMeal(ctx, DiaryActor{}, meal)
	if !hook.fired || ctx.Err() != context.Canceled {
		t.Fatal("fault driver did not cancel the caller during a real COMMIT")
	}
	if err != nil || !result.Created || result.MealID == 0 {
		t.Fatalf("committed camera meal: got %+v, err %v", result, err)
	}
	replay, err := s.AddCameraMeal(context.Background(), DiaryActor{}, meal)
	if err != nil || replay.Created || replay.MealID != result.MealID {
		t.Fatalf("replay: got %+v, err %v; want existing meal %d", replay, err, result.MealID)
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meals WHERE created_via = 'camera'"); n != 1 {
		t.Fatalf("camera meals after replay: %d, want 1", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM nutrition_meal_items WHERE meal_id = ?", result.MealID); n != 1 {
		t.Fatalf("camera meal items after replay: %d, want 1", n)
	}
	if n := countRows(t, database, "SELECT count(*) FROM audit_events WHERE action = ?", AuditActionNutritionMealCreate); n != 1 {
		t.Fatalf("meal creation audit rows after replay: %d, want 1", n)
	}
}
