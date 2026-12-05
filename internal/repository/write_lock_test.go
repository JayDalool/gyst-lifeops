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

	start := time.Now()
	err = repo.AddGoalProgress(goal.ID, "2026-12-04", 1, "")
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 5 {
		t.Fatalf("got %v, want SQLITE_BUSY", err)
	}
	if waited := time.Since(start); waited < 80*time.Millisecond {
		t.Errorf("returned after %v without waiting for the lock", waited)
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
