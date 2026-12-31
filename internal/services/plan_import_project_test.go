package services

import (
	"fmt"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-223: plan import creates projects with no links through
// Repo.CreateProject; they land in the dashboard roadmap. The project form
// now refuses unknown links, and this pins that import is unchanged.
func TestImportAIPlanProjectKeepsDashboardRoadmap(t *testing.T) {
	t.Parallel()
	svc, _ := testServiceDB(t)
	rm := models.Roadmap{Name: "Fictional Dashboard Roadmap", Status: "active", Privacy: "private", Featured: true}
	if err := svc.Repo.CreateRoadmap(&rm); err != nil {
		t.Fatal(err)
	}
	dash, err := svc.Repo.GetDashboardRoadmap()
	if err != nil {
		t.Fatal(err)
	}
	plan := models.AIPlan{Projects: []models.AIPlanProject{{Name: "Orbit Imported", Category: "other", Status: "active"}}}
	loc, err := svc.ImportAIPlan(plan, "new", 0)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if _, err := fmt.Sscanf(loc, "/projects/%d", &id); err != nil {
		t.Fatal(err)
	}
	p, err := svc.Repo.ProjectByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if p.RoadmapID != dash.ID || p.ParentProjectID != 0 || p.DependsOnProjectID != 0 {
		t.Fatalf("imported project roadmap/parent/dep = %d/%d/%d, want %d/0/0", p.RoadmapID, p.ParentProjectID, p.DependsOnProjectID, dash.ID)
	}
}
