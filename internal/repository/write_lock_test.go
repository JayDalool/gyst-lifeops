package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/models"
)

func lockWriteConnection(t *testing.T, db *sql.DB) *sql.Conn {
	t.Helper()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.ExecContext(context.Background(), "ROLLBACK") })
	return conn
}

func TestReadBeforeWriteSavesWaitForSQLite(t *testing.T) {
	for _, hold := range []time.Duration{time.Millisecond, 20 * time.Millisecond, 200 * time.Millisecond} {
		t.Run(hold.String(), func(t *testing.T) {
			repo := testRepository(t)
			goal := models.Goal{Title: "Read books", TargetValue: 2}
			if err := repo.CreateGoal(&goal, "2026-12-04"); err != nil {
				t.Fatal(err)
			}
			task := models.Task{Title: "Check notes"}
			if err := repo.CreateTask(&task); err != nil {
				t.Fatal(err)
			}
			parent := models.Project{Name: "Parent"}
			child := models.Project{Name: "Child"}
			moved := models.Project{Name: "Moved"}
			for _, project := range []*models.Project{&parent, &child, &moved} {
				if err := repo.CreateProject(project); err != nil {
					t.Fatal(err)
				}
			}
			statsBefore, err := repo.PlayerStats()
			if err != nil {
				t.Fatal(err)
			}
			child.ParentProjectID = parent.ID
			child.ProjectKind = "subproject"
			child.Name = "Edited child"

			lock := lockWriteConnection(t, repo.db)
			ready, done := make(chan struct{}), make(chan error, 8)
			var workers sync.WaitGroup
			start := func(name string, save func() error) {
				workers.Add(1)
				go func() {
					defer workers.Done()
					ready <- struct{}{}
					if err := save(); err != nil {
						done <- fmt.Errorf("%s: %w", name, err)
					}
				}()
			}
			for i := 1; i <= 3; i++ {
				start("goal progress", func() error {
					return repo.AddGoalProgress(goal.ID, fmt.Sprintf("2026-12-%02d", i), float64(i), "")
				})
				start("task checklist", func() error {
					return repo.AddTaskChecklistItems(task.ID, []models.TaskChecklistItem{
						{Title: fmt.Sprint("Check ", i), Status: "completed"},
					})
				})
			}
			start("project update", func() error { return repo.UpdateProject(&child) })
			start("project move", func() error { return repo.MoveProject(moved.ID, parent.ID, "subproject") })
			for i := 0; i < 8; i++ {
				<-ready
			}
			began := time.Now()
			time.Sleep(hold)
			_, releaseErr := lock.ExecContext(context.Background(), "COMMIT")
			workers.Wait()
			t.Logf("saved 8 operations after holding the lock for %s (%s to release and finish)", hold, time.Since(began))
			close(done)
			if releaseErr != nil {
				t.Fatal(releaseErr)
			}
			for err := range done {
				t.Error(err)
			}

			gotGoal, err := repo.GoalByID(goal.ID)
			if err != nil || gotGoal.CurrentValue != 3 || gotGoal.Status != "completed" {
				t.Fatalf("goal value %v, status %q, error %v", gotGoal.CurrentValue, gotGoal.Status, err)
			}
			entries, err := repo.GoalProgressEntries(goal.ID)
			if err != nil || len(entries) != 3 {
				t.Fatalf("goal entries %v, error %v", entries, err)
			}
			items, err := repo.TaskChecklist(task.ID)
			if err != nil || len(items) != 3 {
				t.Fatalf("checklist items %v, error %v", items, err)
			}
			for i, item := range items {
				if item.SortOrder != i+1 || item.Status != "completed" || item.CompletedAt == "" {
					t.Errorf("checklist item %+v", item)
				}
			}
			gotChild, err := repo.ProjectByID(child.ID)
			if err != nil || gotChild.Name != child.Name || gotChild.ParentProjectID != parent.ID {
				t.Fatalf("edited project %+v, error %v", gotChild, err)
			}
			gotMoved, err := repo.ProjectByID(moved.ID)
			if err != nil || gotMoved.ParentProjectID != parent.ID || gotMoved.ProjectKind != "subproject" {
				t.Fatalf("moved project %+v, error %v", gotMoved, err)
			}
			statsAfter, err := repo.PlayerStats()
			if err != nil || statsAfter != statsBefore {
				t.Fatalf("stars changed from %d to %d, error %v", statsBefore.TotalStars, statsAfter.TotalStars, err)
			}
			completions, err := repo.TaskCompletionsBetween("2026-12-01", "2026-12-04")
			if err != nil || len(completions) != 0 {
				t.Fatalf("unexpected task completions %v, error %v", completions, err)
			}
			var integrity string
			if err := repo.db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
				t.Fatalf("database integrity %q, error %v", integrity, err)
			}
		})
	}
}

// A save must not return while another connection holds the write lock. The
// check is "has not returned yet", never how long it waited, so it does not
// depend on wall-clock time. Once the lock is released the save completes.
func TestReadBeforeWriteSaveWaitsForLockThenCompletes(t *testing.T) {
	repo := testRepository(t)
	repo.db.SetMaxOpenConns(2)
	goal := models.Goal{Title: "Read books", TargetValue: 2}
	if err := repo.CreateGoal(&goal, "2026-12-04"); err != nil {
		t.Fatal(err)
	}
	lock := lockWriteConnection(t, repo.db)

	done := make(chan error, 1)
	go func() { done <- repo.AddGoalProgress(goal.ID, "2026-12-04", 1, "waited") }()

	select {
	case err := <-done:
		t.Fatalf("save returned %v while another connection held the write lock", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := lock.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("save after release: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("save did not complete after the lock was released")
	}
	entries, err := repo.GoalProgressEntries(goal.ID)
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries after release: %v, error %v", entries, err)
	}
}

// With the lock held for the whole run and a short busy_timeout, the save
// gives up with SQLITE_BUSY and writes nothing. The outcome does not depend on
// elapsed time: the lock is held until the save has returned.
func TestReadBeforeWriteSaveTimesOutWithoutWriting(t *testing.T) {
	repo := testRepository(t)
	repo.db.SetMaxOpenConns(2)
	goal := models.Goal{Title: "Read books", TargetValue: 2}
	if err := repo.CreateGoal(&goal, "2026-12-04"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	lock := lockWriteConnection(t, repo.db)

	// Shorten the timeout on the only connection available to the save.
	conn, err := repo.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.ExecContext(ctx, "PRAGMA busy_timeout=100")
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- repo.AddGoalProgress(goal.ID, "2026-12-04", 1, "") }()
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("save with a 100 ms busy timeout did not return")
	}
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 5 {
		t.Fatalf("got %v, want SQLITE_BUSY", err)
	}
	if _, err := lock.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	entries, err := repo.GoalProgressEntries(goal.ID)
	if err != nil || len(entries) != 0 {
		t.Fatalf("timed-out save wrote %v, error %v", entries, err)
	}
	if err := repo.AddGoalProgress(goal.ID, "2026-12-04", 1, "retry"); err != nil {
		t.Fatalf("save after releasing lock: %v", err)
	}
}

func TestImmediateSaveCancellationReleasesTransaction(t *testing.T) {
	repo := testRepository(t)
	repo.db.SetMaxOpenConns(1)
	goal := models.Goal{Title: "Read books", TargetValue: 2}
	if err := repo.CreateGoal(&goal, "2026-12-04"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := repo.immediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `INSERT INTO goal_progress_entries (goal_id, entry_date, value)
			VALUES (?, '2026-12-04', 1)`, goal.ID); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled transaction returned %v", err)
	}
	if err := repo.AddGoalProgressContext(ctx, goal.ID, "2026-12-04", 1, "cancelled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("save with cancelled context returned %v", err)
	}
	if got := repo.db.Stats().InUse; got != 0 {
		t.Fatalf("%d connections held after cancellation", got)
	}
	retryCtx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := repo.AddGoalProgressContext(retryCtx, goal.ID, "2026-12-04", 2, "retry"); err != nil {
		t.Fatalf("save after cancellation: %v", err)
	}
	entries, err := repo.GoalProgressEntries(goal.ID)
	if err != nil || len(entries) != 1 || entries[0].Value != 2 {
		t.Fatalf("entries after cancellation and retry: %v, error %v", entries, err)
	}
}

// Cancelling inside each changed save must roll it back: the hook runs inside
// the write transaction, so the cancel lands after the save has started.
func TestCancelInsideEachContextSaveRollsBack(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, r *Repository) func(ctx context.Context) error
		count func(t *testing.T, r *Repository) int
	}{
		{
			name: "goal progress",
			setup: func(t *testing.T, r *Repository) func(ctx context.Context) error {
				goal := models.Goal{Title: "Read books", TargetValue: 2}
				if err := r.CreateGoal(&goal, "2026-12-04"); err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
					return r.AddGoalProgressContext(ctx, goal.ID, "2026-12-04", 1, "cancelled")
				}
			},
			count: func(t *testing.T, r *Repository) int {
				var n int
				if err := r.db.QueryRow("SELECT count(*) FROM goal_progress_entries").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			},
		},
		{
			name: "task checklist",
			setup: func(t *testing.T, r *Repository) func(ctx context.Context) error {
				task := models.Task{Title: "Plan", Status: "pending", RepeatType: "none", ProofType: "none"}
				if err := r.CreateTask(&task); err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
					return r.AddTaskChecklistItemsContext(ctx, task.ID, []models.TaskChecklistItem{{Title: "step", Status: "pending"}})
				}
			},
			count: func(t *testing.T, r *Repository) int {
				var n int
				if err := r.db.QueryRow("SELECT count(*) FROM task_checklist_items").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			},
		},
		{
			name: "project update",
			setup: func(t *testing.T, r *Repository) func(ctx context.Context) error {
				project := models.Project{Name: "Before", Status: "active", ProjectKind: "project"}
				if err := r.CreateProject(&project); err != nil {
					t.Fatal(err)
				}
				project.Name = "After"
				return func(ctx context.Context) error {
					return r.UpdateProjectContext(ctx, &project)
				}
			},
			count: func(t *testing.T, r *Repository) int {
				var n int
				if err := r.db.QueryRow("SELECT count(*) FROM projects WHERE name = 'After'").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			},
		},
		{
			name: "project move",
			setup: func(t *testing.T, r *Repository) func(ctx context.Context) error {
				parent := models.Project{Name: "Parent", Status: "active", ProjectKind: "project"}
				if err := r.CreateProject(&parent); err != nil {
					t.Fatal(err)
				}
				child := models.Project{Name: "Child", Status: "active", ProjectKind: "project"}
				if err := r.CreateProject(&child); err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
					return r.MoveProjectContext(ctx, child.ID, parent.ID, "project")
				}
			},
			count: func(t *testing.T, r *Repository) int {
				var n int
				if err := r.db.QueryRow("SELECT count(*) FROM projects WHERE parent_project_id IS NOT NULL").Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testRepository(t)
			r.db.SetMaxOpenConns(1)
			save := tc.setup(t, r)
			before := tc.count(t, r)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			immediateTxBodyHook = func(context.Context) { cancel() }
			err := save(ctx)
			immediateTxBodyHook = nil
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel inside save returned %v, want context.Canceled", err)
			}
			if got := r.db.Stats().InUse; got != 0 {
				t.Fatalf("%d connections held after cancel inside save", got)
			}
			if after := tc.count(t, r); after != before {
				t.Fatalf("cancelled save changed rows: before %d, after %d", before, after)
			}
			if err := save(context.Background()); err != nil {
				t.Fatalf("save after cancel: %v", err)
			}
		})
	}
}
