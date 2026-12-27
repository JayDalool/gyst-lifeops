package services

import (
	"context"
	"errors"
	"testing"

	"lifeops-tracker/internal/models"
)

// ImportAIPlanContext must hand the request context to the repository: a
// cancelled request writes nothing and reports the cancel.
func TestImportAIPlanContextPassesCancelToRepository(t *testing.T) {
	t.Parallel()
	svc, database := testServiceDB(t)
	task := models.Task{Title: "Plan", Status: "pending", RepeatType: "none", ProofType: "none"}
	if err := svc.Repo.CreateTask(&task); err != nil {
		t.Fatal(err)
	}
	plan := models.AIPlan{Title: "Plan", Tasks: []models.AIPlanTask{{Title: "step", Status: "pending"}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.ImportAIPlanContext(ctx, plan, "task", task.ID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled import returned %v, want context.Canceled", err)
	}
	var n int
	if err := database.QueryRow("SELECT count(*) FROM task_checklist_items").Scan(&n); err != nil || n != 0 {
		t.Fatalf("cancelled import wrote %d checklist rows, error %v", n, err)
	}
}
