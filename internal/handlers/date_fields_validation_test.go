package handlers

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-213: the six date fields are checked on their RAW posted value on every
// write path. Dates here are synthetic.

func dateTestHandler(t *testing.T) (*Handler, *sql.DB) {
	t.Helper()
	database := migratedTestDB(t)
	h := New(services.New(repository.New(database)), "../../web/templates")
	h.AllowPublicFeeds = true
	return h, database
}

func countRows(t *testing.T, database *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := database.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// rawDateInputs are the bad shapes every date field must refuse.
func rawDateInputs() []string {
	return append(append([]string{}, malformedDates...), " 2026-01-15", "2026-01-15 ", "\t2026-01-15", "   ")
}

type datePath struct {
	name   string
	field  string
	table  string
	submit func(t *testing.T, h *Handler, value string) *httptest.ResponseRecorder
}

func dateWritePaths(t *testing.T, h *Handler) []datePath {
	t.Helper()
	project := models.Project{Name: "Existing", StartDate: "2026-02-01", TargetDate: "2026-03-01"}
	if err := h.Service.Repo.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	course := models.Course{Name: "Existing course", Status: "active", TargetDate: "2026-04-01"}
	if err := h.Service.Repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	form := func(path, field string, extra url.Values) func(*testing.T, *Handler, string) *httptest.ResponseRecorder {
		return func(t *testing.T, h *Handler, value string) *httptest.ResponseRecorder {
			v := url.Values{field: {value}}
			for k, vs := range extra {
				v[k] = vs
			}
			return postForm(t, h, path, v)
		}
	}
	pid := fmt.Sprint(project.ID)
	cid := fmt.Sprint(course.ID)
	return []datePath{
		{"new project start", "start_date", "projects", form("/projects/new", "start_date", url.Values{"name": {"P"}})},
		{"new project target", "target_date", "projects", form("/projects/new", "target_date", url.Values{"name": {"P"}})},
		{"edit project start", "start_date", "projects", form("/projects/"+pid+"/edit", "start_date", url.Values{"name": {"Existing"}})},
		{"edit project target", "target_date", "projects", form("/projects/"+pid+"/edit", "target_date", url.Values{"name": {"Existing"}})},
		{"project item", "due_date", "project_items", form("/projects/"+pid+"/items", "due_date", url.Values{"title": {"Item"}})},
		{"weekly review", "week_start", "roadmap_weekly_reviews", form("/roadmap/weekly-review", "week_start", url.Values{"finished": {"x"}})},
		{"new course", "target_date", "courses", form("/courses/new", "target_date", url.Values{"name": {"C"}})},
		{"edit course", "target_date", "courses", form("/courses/"+cid+"/edit", "target_date", url.Values{"name": {"Existing course"}})},
		{"course block", "due_date", "learning_blocks", form("/courses/"+cid+"/blocks", "due_date", url.Values{"title": {"B"}})},
	}
}

func TestDateFieldsRefuseBadRawValuesWithoutWriting(t *testing.T) {
	h, database := dateTestHandler(t)
	pinClock(t, h, "2026-07-16T04:30:00Z")
	paths := dateWritePaths(t, h)
	snapshot := func(table string) string {
		rows, err := database.Query("SELECT * FROM " + table + " ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var b strings.Builder
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "%v\n", vals)
		}
		return b.String()
	}
	for _, p := range paths {
		for _, bad := range rawDateInputs() {
			t.Run(p.name+" "+bad, func(t *testing.T) {
				before := snapshot(p.table)
				rec := p.submit(t, h, bad)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status %d; want 400", rec.Code)
				}
				if !strings.Contains(rec.Body.String(), p.field) {
					t.Fatalf("body %q does not name %s", rec.Body.String(), p.field)
				}
				if after := snapshot(p.table); after != before {
					t.Fatalf("table %s changed:\n%s\n--\n%s", p.table, before, after)
				}
			})
		}
	}
}

func TestDateFieldsStillAcceptEmptyAndRealDays(t *testing.T) {
	h, database := dateTestHandler(t)
	pinClock(t, h, "2026-07-16T04:30:00Z")
	for _, p := range dateWritePaths(t, h) {
		for _, good := range []string{"", "2026-01-15"} {
			if p.field == "week_start" && good == "" {
				continue // covered below: it defaults to this week
			}
			t.Run(p.name+" "+good, func(t *testing.T) {
				rec := p.submit(t, h, good)
				if rec.Code != http.StatusSeeOther {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
			})
		}
	}
	if n := countRows(t, database, "SELECT COUNT(*) FROM project_items WHERE due_date = '2026-01-15'"); n != 1 {
		t.Fatalf("saved real due date rows = %d", n)
	}
}

func TestWeeklyReviewRawEmptyStoresThisWeeksMonday(t *testing.T) {
	h, database := dateTestHandler(t)
	pinClock(t, h, "2026-07-16T04:30:00Z") // Wednesday 2026-07-15 local
	if rec := postForm(t, h, "/roadmap/weekly-review", url.Values{"week_start": {""}, "finished": {"x"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	var got string
	if err := database.QueryRow("SELECT week_start FROM roadmap_weekly_reviews").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "2026-07-13" {
		t.Fatalf("week_start = %q, want 2026-07-13", got)
	}
}

// Bad dates already stored (hand-edited rows) must not break any page or feed.
func storeBadDates(t *testing.T, h *Handler, database *sql.DB) (projectID, courseID, blockID int64) {
	t.Helper()
	project := models.Project{Name: "Odd project"}
	if err := h.Service.Repo.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	course := models.Course{Name: "Odd course", Status: "active"}
	if err := h.Service.Repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	block := models.LearningBlock{CourseID: course.ID, Title: "Odd block"}
	if err := h.Service.Repo.CreateLearningBlock(&block); err != nil {
		t.Fatal(err)
	}
	item := models.ProjectItem{ProjectID: project.ID, Title: "Odd item"}
	if err := h.Service.Repo.CreateProjectItem(&item); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		fmt.Sprintf("UPDATE projects SET start_date = '2026-02-30', target_date = '9999-12-31' WHERE id = %d", project.ID),
		fmt.Sprintf("UPDATE project_items SET due_date = '2026-13-45' WHERE id = %d", item.ID),
		fmt.Sprintf("UPDATE courses SET target_date = '<b>x</b>' WHERE id = %d", course.ID),
		fmt.Sprintf("UPDATE learning_blocks SET due_date = '2026-02-30' WHERE id = %d", block.ID),
		"INSERT INTO roadmap_weekly_reviews (week_start, finished) VALUES ('', 'x')",
	} {
		if _, err := database.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return project.ID, course.ID, block.ID
}

func TestPagesAndFeedsOpenWithBadDatesStored(t *testing.T) {
	h, database := dateTestHandler(t)
	pinClock(t, h, "2026-07-16T04:30:00Z")
	pid, cid, _ := storeBadDates(t, h, database)
	for _, path := range []string{
		"/courses/calendar.ics", "/projects/calendar.ics", "/roadmap", "/today", "/galaxy",
		fmt.Sprintf("/projects/%d", pid), fmt.Sprintf("/projects/%d/edit", pid),
		fmt.Sprintf("/courses/%d", cid), fmt.Sprintf("/courses/%d/edit", cid),
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d", path, rec.Code)
			}
		})
	}
}

func TestEditPagesNameABadSavedDateAndClearOrRefuse(t *testing.T) {
	h, database := dateTestHandler(t)
	pinClock(t, h, "2026-07-16T04:30:00Z")
	pid, cid, _ := storeBadDates(t, h, database)
	get := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	body := get(fmt.Sprintf("/projects/%d/edit", pid))
	if !strings.Contains(body, "The saved start date (2026-02-30) is not a real date") {
		t.Fatalf("project edit has no start date notice")
	}
	body = get(fmt.Sprintf("/courses/%d/edit", cid))
	if !strings.Contains(body, "The saved target date (&lt;b&gt;x&lt;/b&gt;) is not a real date") || strings.Contains(body, "<b>x</b>") {
		t.Fatalf("course edit notice missing or not escaped")
	}

	// Saving the bad value again is refused and changes nothing.
	rec := postForm(t, h, fmt.Sprintf("/projects/%d/edit", pid), url.Values{"name": {"Odd project"}, "start_date": {"2026-02-30"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad value status %d", rec.Code)
	}
	if got := countRows(t, database, "SELECT COUNT(*) FROM projects WHERE start_date = '2026-02-30'"); got != 1 {
		t.Fatalf("stored bad value changed")
	}
	// Clearing it saves.
	rec = postForm(t, h, fmt.Sprintf("/projects/%d/edit", pid), url.Values{"name": {"Odd project"}, "start_date": {""}, "target_date": {""}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("clear status %d", rec.Code)
	}
	if got := countRows(t, database, "SELECT COUNT(*) FROM projects WHERE start_date IS NULL OR start_date = ''"); got != 1 {
		t.Fatalf("start date not cleared")
	}
	rec = postForm(t, h, fmt.Sprintf("/courses/%d/edit", cid), url.Values{"name": {"Odd course"}, "target_date": {""}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("course clear status %d", rec.Code)
	}
	if got := countRows(t, database, "SELECT COUNT(*) FROM courses WHERE target_date IS NULL OR target_date = ''"); got != 1 {
		t.Fatalf("course target date not cleared")
	}
}
