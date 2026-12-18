package handlers

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-223: a project save naming a roadmap, parent or dependency that does
// not exist must answer a clear 422 with the form, not a 500 from the foreign
// key. All names below are synthetic.

const linkBanner = "A choice on this form is no longer available:"

func countProjects(t *testing.T, database *sql.DB) int {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT count(*) FROM projects`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustRoadmap(t *testing.T, h *Handler, name string, archived bool) models.Roadmap {
	t.Helper()
	rm := models.Roadmap{Name: name, Status: "active", Privacy: "private"}
	if err := h.Service.Repo.CreateRoadmap(&rm); err != nil {
		t.Fatal(err)
	}
	if archived {
		if err := h.Service.Repo.ArchiveRoadmap(rm.ID); err != nil {
			t.Fatal(err)
		}
	}
	return rm
}

func wantRefusal(t *testing.T, code int, body string) {
	t.Helper()
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422: %s", code, body)
	}
	for _, want := range []string{"Not saved", linkBanner, `role="alert"`} {
		if !strings.Contains(body, want) {
			t.Errorf("response missing %q", want)
		}
	}
	for _, leak := range []string{"sqlite", "constraint", "SQL", "9999"} {
		if strings.Contains(body, leak) {
			t.Errorf("response leaks %q", leak)
		}
	}
}

func TestProjectSaveRefusesUnknownLink(t *testing.T) {
	for _, isNew := range []bool{true, false} {
		for _, field := range []string{"roadmap_id", "parent_project_id", "depends_on_project_id"} {
			t.Run(fmt.Sprintf("new=%v/%s", isNew, field), func(t *testing.T) {
				h, database := cycleHandler(t)
				kept := cycleProject(t, h, "Fictional Kept Orbit", 0)
				path := "/projects/new"
				if !isNew {
					path = fmt.Sprintf("/projects/%d/edit", kept.ID)
				}
				before := countProjects(t, database)
				form := url.Values{
					"name": {"Orbit Typed Name"}, "notes": {"Fictional typed notes"},
					"status": {"active"}, "project_kind": {"main"}, field: {"9999"},
				}
				rec := serve(h, http.MethodPost, path, form)
				body := rec.Body.String()
				wantRefusal(t, rec.Code, body)
				for _, want := range []string{"Orbit Typed Name", "Fictional typed notes"} {
					if !strings.Contains(body, want) {
						t.Errorf("typed value %q not echoed", want)
					}
				}
				if countProjects(t, database) != before {
					t.Error("refused save wrote a project")
				}
				if !isNew {
					p, err := h.Service.Repo.ProjectByID(kept.ID)
					if err != nil || p.Name != "Fictional Kept Orbit" {
						t.Errorf("refused edit changed the row: %q %v", p.Name, err)
					}
				}
			})
		}
	}
}

func TestNewProjectArchivedRoadmapRefused(t *testing.T) {
	h, database := cycleHandler(t)
	rm := mustRoadmap(t, h, "Fictional Old Roadmap", true)
	rec := serve(h, http.MethodPost, "/projects/new", url.Values{
		"name": {"Orbit New Typed"}, "status": {"active"}, "roadmap_id": {fmt.Sprint(rm.ID)},
	})
	body := rec.Body.String()
	wantRefusal(t, rec.Code, body)
	if !strings.Contains(body, "Orbit New Typed") {
		t.Error("typed name not echoed")
	}
	if countProjects(t, database) != 0 {
		t.Error("refused create wrote a project")
	}
}

func TestEditProjectOtherArchivedRoadmapRefused(t *testing.T) {
	h, _ := cycleHandler(t)
	live := mustRoadmap(t, h, "Fictional Live Roadmap", false)
	old := mustRoadmap(t, h, "Fictional Old Roadmap", true)
	p := models.Project{Name: "Orbit Edit", ProjectKind: "main", Status: "active", RoadmapID: live.ID, AutoUnlock: true}
	if err := h.Service.Repo.CreateProject(&p); err != nil {
		t.Fatal(err)
	}
	rec := serve(h, http.MethodPost, fmt.Sprintf("/projects/%d/edit", p.ID), url.Values{
		"name": {"Orbit Edit Typed"}, "status": {"active"}, "roadmap_id": {fmt.Sprint(old.ID)},
	})
	body := rec.Body.String()
	wantRefusal(t, rec.Code, body)
	if !strings.Contains(body, "Orbit Edit Typed") {
		t.Error("typed name not echoed")
	}
	// c4: the roadmap the form never offered is not named. This also reaches
	// the roadmap reset in refuseEditProject: without it the render would add
	// the posted archived roadmap as an "(archived)" option.
	if strings.Contains(body, "Fictional Old Roadmap") {
		t.Error("refusal names an archived roadmap the form never offered")
	}
	if !strings.Contains(body, "Fictional Live Roadmap") {
		t.Error("form lost the saved roadmap choice")
	}
	if _, rid, _ := linkRow(t, h, p.ID); rid != live.ID {
		t.Fatalf("roadmap_id = %d, want %d", rid, live.ID)
	}
}

// The save path now looks the project up before checking links, so a missing
// id must stay a plain 404 that writes nothing.
func TestEditMissingProjectPostIs404AndWritesNothing(t *testing.T) {
	h, database := cycleHandler(t)
	before := countProjects(t, database)
	rec := serve(h, http.MethodPost, "/projects/9999/edit", url.Values{
		"name": {"Orbit Ghost"}, "status": {"active"}, "roadmap_id": {"9999"},
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if countProjects(t, database) != before {
		t.Error("404 save wrote a project")
	}
}

func hiddenArchivedProject(t *testing.T, h *Handler) models.Project {
	t.Helper()
	hidden := cycleProject(t, h, "Fictional Hidden Orbit", 0)
	if err := h.Service.Repo.ArchiveProject(hidden.ID); err != nil {
		t.Fatal(err)
	}
	return hidden
}

func TestRefusedLinkFormNamesOnlyOfferedChoices(t *testing.T) {
	for _, isNew := range []bool{true, false} {
		t.Run(fmt.Sprintf("new=%v", isNew), func(t *testing.T) {
			h, _ := cycleHandler(t)
			hidden := hiddenArchivedProject(t, h)
			kept := cycleProject(t, h, "Fictional Kept Orbit", 0)
			path := "/projects/new"
			if !isNew {
				path = fmt.Sprintf("/projects/%d/edit", kept.ID)
			}
			rec := serve(h, http.MethodPost, path, url.Values{
				"name": {"Orbit Typed"}, "status": {"active"},
				"parent_project_id": {fmt.Sprint(hidden.ID)}, "roadmap_id": {"9999"},
			})
			body := rec.Body.String()
			wantRefusal(t, rec.Code, body)
			if strings.Contains(body, "Fictional Hidden Orbit") {
				t.Error("refusal names an archived project the form never offered")
			}
		})
	}
}

func TestCycleRefusalNamesOnlyOfferedChoices(t *testing.T) {
	h, database := cycleHandler(t)
	hidden := hiddenArchivedProject(t, h)
	a := cycleProject(t, h, "Fictional Atlas", 0)
	b := cycleProject(t, h, "Orbit Alpha", a.ID)
	rec := serve(h, http.MethodPost, fmt.Sprintf("/projects/%d/edit", a.ID), url.Values{
		"name": {"Fictional Atlas"}, "status": {"active"},
		"parent_project_id": {fmt.Sprint(b.ID)}, "depends_on_project_id": {fmt.Sprint(hidden.ID)},
	})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "sub-project") {
		t.Fatalf("want the cycle 422, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "Fictional Hidden Orbit") {
		t.Error("cycle refusal names an archived project the form never offered")
	}
	var parent sql.NullInt64
	if err := database.QueryRow(`SELECT parent_project_id FROM projects WHERE id = ?`, a.ID).Scan(&parent); err != nil || parent.Valid {
		t.Fatalf("row changed: %v %v", parent, err)
	}
}

func TestEditProjectOwnArchivedRoadmapStillSaves(t *testing.T) {
	h, _ := cycleHandler(t)
	rm := mustRoadmap(t, h, "Fictional Own Roadmap", false)
	p := models.Project{Name: "Orbit Own", ProjectKind: "main", Status: "active", RoadmapID: rm.ID, AutoUnlock: true}
	if err := h.Service.Repo.CreateProject(&p); err != nil {
		t.Fatal(err)
	}
	if err := h.Service.Repo.ArchiveRoadmap(rm.ID); err != nil {
		t.Fatal(err)
	}
	rec := serve(h, http.MethodPost, fmt.Sprintf("/projects/%d/edit", p.ID), url.Values{
		"name": {"Orbit Own Renamed"}, "status": {"active"}, "roadmap_id": {fmt.Sprint(rm.ID)},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303: %s", rec.Code, rec.Body.String())
	}
	got, err := h.Service.Repo.ProjectByID(p.ID)
	if err != nil || got.Name != "Orbit Own Renamed" || got.RoadmapID != rm.ID {
		t.Fatalf("saved %q roadmap %d, %v", got.Name, got.RoadmapID, err)
	}
}

// Option A: only unknown parent/depends-on are refused; an existing archived
// one keeps saving, as before.
func TestNewProjectArchivedParentAndDependsOnStillSave(t *testing.T) {
	h, _ := cycleHandler(t)
	parent := hiddenArchivedProject(t, h)
	dep := cycleProject(t, h, "Fictional Old Dep", 0)
	if err := h.Service.Repo.ArchiveProject(dep.ID); err != nil {
		t.Fatal(err)
	}
	rec := serve(h, http.MethodPost, "/projects/new", url.Values{
		"name": {"Orbit Child"}, "status": {"active"},
		"parent_project_id": {fmt.Sprint(parent.ID)}, "depends_on_project_id": {fmt.Sprint(dep.ID)},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303: %s", rec.Code, rec.Body.String())
	}
	var id int64
	if _, err := fmt.Sscanf(rec.Header().Get("Location"), "/projects/%d", &id); err != nil {
		t.Fatal(err)
	}
	if p, _, d := linkRow(t, h, id); p != parent.ID || d != dep.ID {
		t.Fatalf("links %d/%d, want %d/%d", p, d, parent.ID, dep.ID)
	}
}

func TestEditProjectArchivedParentAndDependsOnStillSave(t *testing.T) {
	h, _ := cycleHandler(t)
	parent := hiddenArchivedProject(t, h)
	dep := cycleProject(t, h, "Fictional Old Dep", 0)
	if err := h.Service.Repo.ArchiveProject(dep.ID); err != nil {
		t.Fatal(err)
	}
	p := cycleProject(t, h, "Orbit Edit", 0)
	rec := serve(h, http.MethodPost, fmt.Sprintf("/projects/%d/edit", p.ID), url.Values{
		"name": {"Orbit Edit"}, "status": {"active"},
		"parent_project_id": {fmt.Sprint(parent.ID)}, "depends_on_project_id": {fmt.Sprint(dep.ID)},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if pp, _, d := linkRow(t, h, p.ID); pp != parent.ID || d != dep.ID {
		t.Fatalf("links %d/%d, want %d/%d", pp, d, parent.ID, dep.ID)
	}
}
