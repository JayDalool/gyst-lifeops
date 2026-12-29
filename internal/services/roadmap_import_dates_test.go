package services

import (
	"errors"
	"testing"
	"time"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-213: roadmap import dates must be real days. Dates are synthetic.

var importToday = time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC)

func TestParseFlexibleDateRefusesYearZero(t *testing.T) {
	for _, v := range []string{"0000-01-01", "0000-06-01"} {
		if got := parseFlexibleDate(v, importToday); got != "" {
			t.Fatalf("parseFlexibleDate(%q) = %q; want empty", v, got)
		}
	}
	if got := parseFlexibleDate("2026-09-30", importToday); got != "2026-09-30" {
		t.Fatalf("real date = %q", got)
	}
}

func TestInferDateFromTextSkipsImpossibleDates(t *testing.T) {
	for _, v := range []string{"Due: 2026-13-45", "Deadline: 2026-02-30", "Deadline: 0000-06-01"} {
		if got := inferDateFromText(v, importToday); got != "" {
			t.Fatalf("inferDateFromText(%q) = %q; want empty", v, got)
		}
	}
	// A bad ISO-looking match does not hide a later real one.
	if got := inferDateFromText("was 2026-02-30, now 2026-03-04", importToday); got != "2026-03-04" {
		t.Fatalf("got %q", got)
	}
}

func TestImportRoadmapPlanBadMilestoneDateWritesNothing(t *testing.T) {
	t.Parallel()
	svc, database := testServiceDB(t)
	plan := models.RoadmapImportPlan{Projects: []models.RoadmapProjectPlan{{
		Name:       "P",
		Milestones: []models.RoadmapMilestonePlan{{Title: "M", DueDate: "2026-02-30"}},
	}}}
	if _, err := svc.Repo.ImportRoadmapPlan(plan); !errors.Is(err, repository.ErrInvalidDate) {
		t.Fatalf("err = %v", err)
	}
	for _, table := range []string{"projects", "roadmap_milestones", "roadmap_imports"} {
		var n int
		if err := database.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s rows = %d (%v)", table, n, err)
		}
	}
}
