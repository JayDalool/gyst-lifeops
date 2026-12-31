package handlers

import (
	"context"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// The ICS endpoints must return 200 with a text/calendar content type and a
// real VCALENDAR body (not HTML).
func TestCalendarICSResponse(t *testing.T) {
	h := testHandler(t)

	course := models.Course{Name: "SQL Course", Status: "active"}
	if err := h.Service.Repo.CreateCourse(&course); err != nil {
		t.Fatalf("course: %v", err)
	}
	if err := h.Service.Repo.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "Deadline", BlockType: "assignment", DueDate: "2026-07-05"}); err != nil {
		t.Fatalf("block: %v", err)
	}

	for _, path := range []string{"/calendar.ics", "/courses/calendar.ics", "/projects/calendar.ics"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s status %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/calendar") {
			t.Fatalf("%s content-type = %q, want text/calendar", path, ct)
		}
		if !strings.HasPrefix(rec.Body.String(), "BEGIN:VCALENDAR") {
			t.Fatalf("%s body is not an ICS calendar", path)
		}
	}
}

// /courses/{id}/calendar.ics resolves to a single course (the .ics suffix must
// not be parsed as an action).
func TestSingleCourseICSRoute(t *testing.T) {
	h := testHandler(t)
	course := models.Course{Name: "One", Status: "active"}
	h.Service.Repo.CreateCourse(&course)
	h.Service.Repo.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "L1", BlockType: "lesson", DueDate: "2026-07-05"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/courses/1/calendar.ics", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), "BEGIN:VCALENDAR") {
		t.Fatalf("single-course ics failed: status %d", rec.Code)
	}
}

func TestRenderCoursesList(t *testing.T) {
	renderOK(t, "courses_list.html", CourseListData{
		Page:    "courses",
		BaseURL: "https://gyst.example",
		Courses: []models.CourseWithProgress{
			{
				Course:          models.Course{ID: 1, Name: "SQL Bootcamp", Provider: "Udemy", Instructor: "Jose", Status: "active", ProgressPercent: 40, URL: "https://udemy.com/sql"},
				BlockCount:      6,
				CompletedBlocks: 2,
				HasNextBlock:    true,
				NextBlock:       models.LearningBlock{Title: "Joins", BlockType: "lesson"},
				HasNextDeadline: true,
				NextDeadline:    models.LearningBlock{Title: "Project", DueDate: "2026-07-10"},
			},
		},
	})
	renderOK(t, "courses_list.html", CourseListData{Page: "courses"})
}

func TestRenderCourseDetail(t *testing.T) {
	renderOK(t, "course_detail.html", CourseDetailData{
		Page:             "courses",
		Today:            "2026-06-30",
		BaseURL:          "https://gyst.example",
		BlockTypeOptions: services.BlockTypeOptions(),
		Course:           models.Course{ID: 1, Name: "AI Course", Provider: "Coursera", Status: "active", ProgressPercent: 25, URL: "https://x", Notes: "deep learning", TargetDate: "2026-09-01"},
		Blocks: []models.LearningBlock{
			{ID: 1, Title: "Lesson 1", BlockType: "lesson", Status: "completed", URL: "https://x/1"},
			{ID: 2, Title: "Study session", BlockType: "study", Status: "pending", DueDate: "2026-07-01", StartTime: "14:00", EndTime: "15:00", RepeatType: "weekly"},
			{ID: 3, Title: "Final exam", BlockType: "exam", Status: "pending", DueDate: "2026-07-20"},
			{ID: 4, Title: "Postponed bit", BlockType: "module", Status: "postponed"},
		},
		Catchups: []models.LearningBlock{
			{ID: 5, Title: "Catch up module", BlockType: "module", Status: "pending", IsCatchup: true, DueDate: "2026-07-02"},
		},
	})
	renderOK(t, "course_detail.html", CourseDetailData{Page: "courses", Course: models.Course{ID: 9, Name: "Bare", Status: "active"}, BlockTypeOptions: services.BlockTypeOptions()})
}

func TestRenderCourseForm(t *testing.T) {
	renderOK(t, "course_form.html", CourseFormData{Page: "courses", Title: "New Course", Action: "/courses/new", Course: models.Course{Status: "active"}})
	renderOK(t, "course_form.html", CourseFormData{Page: "courses", Title: "Edit Course", Action: "/courses/1/edit", IsEdit: true, Course: models.Course{ID: 1, Name: "X", Status: "paused", ProgressPercent: 50}})
}

func TestRenderTodayWithLearning(t *testing.T) {
	renderOK(t, "today.html", TodayData{
		Page:  "today",
		Today: "2026-06-30",
		Learning: models.TodayLearning{
			Blocks: []models.LearningBlock{
				{ID: 1, CourseID: 2, Title: "Watch lesson", BlockType: "lesson", CourseName: "SQL", DueDate: "2026-06-30"},
			},
		},
	})
	// suggestion path
	renderOK(t, "today.html", TodayData{
		Page:     "today",
		Today:    "2026-06-30",
		Learning: models.TodayLearning{SuggestStudy: true, SuggestCourse: models.Course{ID: 3, Name: "AI"}},
	})
}

// Tokenized feeds: a valid token returns the ICS; a wrong/absent token 404s and
// never reveals whether a token exists.
func TestTokenizedCalendarFeed(t *testing.T) {
	h := testHandler(t)
	course := models.Course{Name: "SQL", Status: "active"}
	h.Service.Repo.CreateCourse(&course)
	h.Service.Repo.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "Deadline", BlockType: "assignment", DueDate: "2026-07-05"})

	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}

	// No token configured yet -> any feed URL 404s.
	if rec := get("/calendar/feed/anything.ics"); rec.Code != 404 {
		t.Fatalf("feed before token = %d, want 404", rec.Code)
	}

	token := newFeedToken(t, h)
	if len(token) < 32 {
		t.Fatalf("generate token: length %d", len(token))
	}

	for _, p := range []string{
		"/calendar/feed/" + token + ".ics",
		"/calendar/feed/" + token + "/courses.ics",
		"/calendar/feed/" + token + "/projects.ics",
	} {
		rec := get(p)
		if rec.Code != 200 {
			t.Fatalf("%s = %d, want 200", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/calendar") {
			t.Fatalf("%s content-type %q", p, ct)
		}
		if !strings.HasPrefix(rec.Body.String(), "BEGIN:VCALENDAR") {
			t.Fatalf("%s not an ICS body", p)
		}
	}

	// Wrong token -> 404.
	if rec := get("/calendar/feed/deadbeef.ics"); rec.Code != 404 {
		t.Fatalf("wrong token = %d, want 404", rec.Code)
	}
	// Unknown scope -> 404.
	if rec := get("/calendar/feed/" + token + "/secrets.ics"); rec.Code != 404 {
		t.Fatalf("bad scope = %d, want 404", rec.Code)
	}

	// Plain /calendar.ics still works without a token (local/dev).
	if rec := get("/calendar.ics"); rec.Code != 200 {
		t.Fatalf("plain calendar.ics = %d, want 200", rec.Code)
	}

	// Revoke disables the feed again.
	if _, err := h.Service.RevokeCalendarToken(context.Background(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: "session:test", Ingress: services.AuditIngressTailnet, TargetRef: "settings:calendar_feed",
	}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if rec := get("/calendar/feed/" + token + ".ics"); rec.Code != 404 {
		t.Fatalf("feed after revoke = %d, want 404", rec.Code)
	}
}

// GYST-220 c7: what the feed holds does not change (#141 and #183 own that).
// With fixed fictional data and a fixed clock, each tokenized feed is
// byte-equal to its plain route and to the service output it is built from.
func TestTokenizedFeedBytesEqualPlainFeeds(t *testing.T) {
	database := migratedTestDB(t)
	if _, err := database.Exec(`UPDATE roadmaps SET privacy = 'public'`); err != nil {
		t.Fatal(err)
	}
	repo := repository.New(database)
	h := New(services.New(repo), "../../web/templates")
	h.AllowPublicFeeds = true
	fixed := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	h.Service.Clock = clock.Clock{Now: func() time.Time { return fixed }, Loc: time.UTC}

	course := models.Course{Name: "Fictional Pottery Course", Status: "active"}
	if err := repo.CreateCourse(&course); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "Glaze quiz", BlockType: "assignment", DueDate: "2026-07-05", StartTime: "09:00", EndTime: "10:00"}); err != nil {
		t.Fatal(err)
	}
	project := models.Project{Name: "Fictional Kite Shop", Status: "active", TargetDate: "2026-08-01"}
	if err := repo.CreateProject(&project); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateProjectItem(&models.ProjectItem{ProjectID: project.ID, Title: "Order string", DueDate: "2026-07-12"}); err != nil {
		t.Fatal(err)
	}

	token := newFeedToken(t, h)
	get := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	base := "http://example.com" // httptest's default Host
	all, _ := h.Service.AllICS(base)
	courses, _ := h.Service.CoursesICS(0, base)
	projects, _ := h.Service.ProjectsICS(base)
	for feed, want := range map[string]struct{ plain, svc string }{
		"/calendar/feed/" + token + ".ics":          {"/calendar.ics", all},
		"/calendar/feed/" + token + "/courses.ics":  {"/courses/calendar.ics", courses},
		"/calendar/feed/" + token + "/projects.ics": {"/projects/calendar.ics", projects},
	} {
		got := get(feed)
		if got != get(want.plain) || got != want.svc {
			t.Errorf("%s differs from %s or from the service output", want.plain+" feed", want.plain)
		}
		if !strings.Contains(got, "BEGIN:VEVENT") {
			t.Errorf("%s feed has no events", want.plain)
		}
	}
	if !strings.Contains(all, "Glaze quiz") || !strings.Contains(all, "Fictional Kite Shop") {
		t.Fatal("fixture events missing from the unified feed")
	}
}

// With public feeds disabled (production default), the plain .ics routes 404
// while the tokenized feeds keep working.
func TestPublicFeedsGated(t *testing.T) {
	h := testHandler(t)
	h.AllowPublicFeeds = false // production default

	course := models.Course{Name: "SQL", Status: "active"}
	h.Service.Repo.CreateCourse(&course)
	h.Service.Repo.CreateLearningBlock(&models.LearningBlock{CourseID: course.ID, Title: "Deadline", BlockType: "assignment", DueDate: "2026-07-05"})

	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code
	}

	for _, p := range []string{"/calendar.ics", "/courses/calendar.ics", "/projects/calendar.ics", "/courses/1/calendar.ics"} {
		if code := get(p); code != 404 {
			t.Fatalf("%s with public feeds off = %d, want 404", p, code)
		}
	}

	// Tokenized feeds remain available.
	token := newFeedToken(t, h)
	for _, p := range []string{
		"/calendar/feed/" + token + ".ics",
		"/calendar/feed/" + token + "/courses.ics",
		"/calendar/feed/" + token + "/projects.ics",
	} {
		if code := get(p); code != 200 {
			t.Fatalf("tokenized %s = %d, want 200", p, code)
		}
	}

	// Flipping the flag on re-enables the plain feeds.
	h.AllowPublicFeeds = true
	if code := get("/calendar.ics"); code != 200 {
		t.Fatalf("/calendar.ics with public feeds on = %d, want 200", code)
	}
}

// The courses page hides the plain .ics buttons when public feeds are off and
// points to Settings instead.
func TestCoursesListHidesPlainFeedWhenGated(t *testing.T) {
	off := renderBody(t, "courses_list.html", CourseListData{Page: "courses", AllowPublicFeeds: false})
	if strings.Contains(off, "/calendar.ics") || strings.Contains(off, "/courses/calendar.ics") {
		t.Fatal("plain feed link shown while gated")
	}
	if !strings.Contains(off, `href="/settings"`) {
		t.Fatal("missing Settings pointer when gated")
	}
	on := renderBody(t, "courses_list.html", CourseListData{Page: "courses", AllowPublicFeeds: true})
	if !strings.Contains(on, "/calendar.ics") {
		t.Fatal("plain feed link missing when allowed")
	}
}

// Settings POST makes then turns off the feed. Since GYST-220 it needs the
// password and answers the make with the links (TestCalendarFeedFormLifecycle
// covers the rest).
func TestSettingsCalendarTokenManagement(t *testing.T) {
	f := newFeedFixture(t)
	if rec := f.post(t, "generate", testPassword); rec.Code != 200 {
		t.Fatalf("settings token generate = %d, want 200", rec.Code)
	}
	if on, _ := f.h.Service.CalendarFeedOn(); !on {
		t.Fatal("token not generated")
	}
	if rec := f.post(t, "revoke", testPassword); rec.Code != 303 {
		t.Fatalf("settings token revoke = %d, want 303", rec.Code)
	}
	if on, _ := f.h.Service.CalendarFeedOn(); on {
		t.Fatal("token not revoked")
	}
}

func TestRenderSettingsFeed(t *testing.T) {
	// The one answer that made the links: links and the warning render.
	links := &calendarFeedLinks{All: "https://gyst.example/calendar/feed/LINK.ics", Courses: "https://gyst.example/calendar/feed/LINK/courses.ics", Projects: "https://gyst.example/calendar/feed/LINK/projects.ics"}
	body := renderBody(t, "settings.html", SettingsData{Page: "settings", CalendarFeed: calendarFeedView{On: true, Links: links}})
	if !strings.Contains(body, links.All) || !strings.Contains(body, links.Projects) {
		t.Fatal("feed URL not rendered")
	}
	if !strings.Contains(body, "like passwords") || !strings.Contains(body, "shown only now") {
		t.Fatal("missing leak or shown-once warning")
	}
	// On, any later page: no link, New links and Turn the feed off, with the password.
	body = renderBody(t, "settings.html", SettingsData{Page: "settings", CalendarFeed: calendarFeedView{On: true}})
	if strings.Contains(body, "/calendar/feed/") {
		t.Fatal("feed URL shown after the reveal")
	}
	for _, want := range []string{"New links", "Turn the feed off", `action="/settings/calendar-token"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("on: missing %q", want)
		}
	}
	// Off: make button, no feed URL.
	body = renderBody(t, "settings.html", SettingsData{Page: "settings"})
	if strings.Contains(body, "/calendar/feed/") || strings.Contains(body, "Turn the feed off") {
		t.Fatal("feed URL or off button shown without a feed")
	}
	if !strings.Contains(body, "Make feed links") {
		t.Fatal("missing make button")
	}
	if !regexp.MustCompile(`(?s)id="calendar-feed".*?name="password" type="password"`).MatchString(body) {
		t.Fatal("the feed form has no password field")
	}
}

// Guard: this feature must not pull in Google API client dependencies. The core
// package golang.org/x/oauth2 is allowed since GYST-291 (plan accepted by Jay,
// vetted by the security seat). Every other OAuth or Google module stays banned:
// google.golang.org/api, cloud.google.com, and every subpackage of oauth2
// (oauth2/google, jws, jwt, ...), checked in go.mod and in every import.
func TestNoOAuthDependencies(t *testing.T) {
	root := filepath.Join("..", "..")
	body, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, banned := range []string{"google.golang.org/api", "cloud.google.com", "golang.org/x/oauth2/"} {
		if strings.Contains(string(body), banned) {
			t.Fatalf("unexpected OAuth/Google dependency present: %s", banned)
		}
	}
	importLine := regexp.MustCompile(`"((?:golang\.org/x/oauth2/|google\.golang\.org/api|cloud\.google\.com)[^"]*)"`)
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		if m := importLine.FindSubmatch(src); m != nil && !strings.HasSuffix(filepath.ToSlash(p), "internal/handlers/courses_test.go") {
			t.Errorf("%s imports %s", filepath.ToSlash(p), m[1])
		}
		return nil
	})
}
