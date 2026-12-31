package services

import (
	"context"
	"database/sql"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-213: plan import keeps only real dates and never half-imports.

func planCount(t *testing.T, database *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := database.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestParseAIPlanDropsBadDueDates(t *testing.T) {
	for _, due := range []string{"0000-01-01", "2026-02-30"} {
		source := "# Plan: P\n\n## Project: Proj\nTarget date: " + due + "\n\n### Task: T\nDue: " + due + "\n"
		plan := ParseAIPlanMarkdown(source, importToday)
		if len(plan.Projects) != 1 || len(plan.Projects[0].Tasks) != 1 {
			t.Fatalf("plan: %#v", plan)
		}
		if plan.Projects[0].TargetDate != "" || plan.Projects[0].Tasks[0].DueDate != "" {
			t.Fatalf("%s kept: %#v", due, plan.Projects[0])
		}
	}
}

func TestImportAIPlanBadSecondProjectDateWritesNothing(t *testing.T) {
	t.Parallel()
	svc, database := testServiceDB(t)
	plan := models.AIPlan{Projects: []models.AIPlanProject{
		{Name: "First", TargetDate: "2026-09-30", Tasks: []models.AIPlanTask{{Title: "A"}}},
		{Name: "Second", TargetDate: "2026-02-30", Tasks: []models.AIPlanTask{{Title: "B"}}},
	}}
	if _, err := svc.ImportAIPlanContext(context.Background(), plan, "", 0); err == nil {
		t.Fatal("want an error")
	}
	if planCount(t, database, "projects") != 0 || planCount(t, database, "project_items") != 0 {
		t.Fatal("rows written")
	}
}

func TestImportAIPlanBadTaskDueIntoExistingProjectWritesNothing(t *testing.T) {
	t.Parallel()
	svc, database := testServiceDB(t)
	project := models.Project{Name: "Existing"}
	if err := svc.Repo.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	plan := models.AIPlan{Tasks: []models.AIPlanTask{{Title: "A", DueDate: "2026-09-01"}, {Title: "B", DueDate: "0000-01-01"}}}
	if _, err := svc.ImportAIPlanContext(context.Background(), plan, "project", project.ID); err == nil {
		t.Fatal("want an error")
	}
	if n := planCount(t, database, "project_items"); n != 0 {
		t.Fatalf("project_items = %d", n)
	}
}
