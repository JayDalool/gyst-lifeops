package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-248 c27: the Training gym strip saves any day of its displayed week, so
// the page names the day it was rendered for. 2026-11-02 05:00Z is 00:00 on the
// 2nd in the app zone.

func gymLogs(t *testing.T, h *Handler) int {
	t.Helper()
	logs, err := h.Service.Repo.TrackerLogsBetween("2026-10-25", "2026-11-12")
	if err != nil {
		t.Fatal(err)
	}
	return len(logs)
}

func postGym(t *testing.T, h *Handler, values url.Values, fetch bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/trackers/gym/toggle", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "http://example.com/health/training")
	if fetch {
		req.Header.Set("X-Requested-With", "fetch")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Replaces TestHealthTrainingGymTrackerStaleDayIsDeferredGap: a page rendered
// on the 1st must not write once the 2nd has begun, for fetch and form posts.
func TestStaleTrainingGymSubmitWritesNothing(t *testing.T) {
	for _, fetch := range []bool{true, false} {
		h := testHandler(t)
		pinClock(t, h, "2026-11-02T05:00:00Z")
		rec := postGym(t, h, url.Values{"log_date": {"2026-11-01"}, "render_day": {"2026-11-01"}}, fetch)
		if fetch && rec.Code != http.StatusConflict {
			t.Fatalf("stale gym fetch: status %d, want 409", rec.Code)
		}
		if !fetch {
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/health/training?stale=day" {
				t.Fatalf("stale gym form: status %d, Location %q", rec.Code, rec.Header().Get("Location"))
			}
		}
		if n := gymLogs(t, h); n != 0 {
			t.Fatalf("stale gym submit (fetch=%v) wrote %d logs", fetch, n)
		}
	}
}

// Jay's answer to Q2 (GYST-248): a submit without the rendered-day marker is an
// old page or a hand-built post; it must refresh, not write.
func TestTrainingGymSubmitWithoutRenderDayIsRefused(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, "2026-11-05T17:00:00Z")
	rec := postGym(t, h, url.Values{"log_date": {"2026-11-05"}}, true)
	if rec.Code != http.StatusConflict {
		t.Fatalf("unmarked gym submit: status %d, want 409", rec.Code)
	}
	if n := gymLogs(t, h); n != 0 {
		t.Fatalf("unmarked gym submit wrote %d logs", n)
	}
}

// A fresh page can still tick an earlier day of its own week (2026-11-05 is a
// Thursday; the week began on the 2nd).
func TestFreshTrainingGymSubmitSavesSelectedEarlierDay(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, "2026-11-05T17:00:00Z")
	rec := postGym(t, h, url.Values{"log_date": {"2026-11-03"}, "render_day": {"2026-11-05"}}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh gym submit: status %d: %s", rec.Code, rec.Body.String())
	}
	logs, err := h.Service.Repo.TrackerLogsBetween("2026-11-03", "2026-11-03")
	if err != nil || len(logs) != 1 {
		t.Fatalf("fresh gym submit for the 3rd wrote %v, error %v", logs, err)
	}
}

func TestTrainingPageSendsItsRenderDayWithEachGymDay(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, "2026-11-05T17:00:00Z")
	body := getProjects(t, h, "/health/training")
	if n := strings.Count(body, `name="render_day" value="2026-11-05"`); n != 7 {
		t.Fatalf("want a render_day marker on each of 7 gym days, got %d", n)
	}
}

// c28: the form-post refusal carries a status the destination can show.
func TestStaleTodayTrackerFormRefusalCarriesStaleStatus(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, "2026-11-02T05:00:00Z")
	rec := postFormFrom(t, h, "/trackers/prayer_isha/toggle", "/today",
		url.Values{"log_date": {"2026-11-01"}})
	if got := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || got != "/today?stale=day" {
		t.Fatalf("stale form refusal: status %d, Location %q", rec.Code, got)
	}
}

// c21/c23/c24: Today, the daily checklist and Tasks opt in to the day rollover
// with the server's own day end; the device zone never decides it.
func TestCurrentDayViewsCarryTheDayMarker(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, "2026-11-02T05:30:00Z")
	want := `data-day-page="2026-11-02" data-day-tz="America/Winnipeg" data-day-ends="2026-11-03T05:00:00Z"`
	for _, path := range []string{"/today", "/checklist", "/tasks", "/tasks?status=completed"} {
		if body := getProjects(t, h, path); !strings.Contains(body, want) {
			t.Errorf("%s lacks %q", path, want)
		}
	}
	// A page that is not a current-day view never opts in, so it is never reloaded.
	if body := getProjects(t, h, "/projects"); strings.Contains(body, "data-day-page") {
		t.Error("/projects must not carry the day marker")
	}
}

// c22: Today and Tomorrow are resolved at save time from the server clock; the
// date field the launcher was opened with (yesterday's "today") is ignored for
// a relative choice and honoured when the person picked a date.
func TestQuickCaptureResolvesRelativeDatesAtSaveTime(t *testing.T) {
	cases := []struct {
		name   string
		values url.Values
		want   string
	}{
		{"today after midnight", url.Values{"due_date": {"2026-11-01"}, "due_relative": {"today"}}, "2026-11-02"},
		{"tomorrow after midnight", url.Values{"due_date": {"2026-11-02"}, "due_relative": {"tomorrow"}}, "2026-11-03"},
		{"explicit date kept", url.Values{"due_date": {"2026-11-10"}}, "2026-11-10"},
		{"explicit date kept when relative cleared", url.Values{"due_date": {"2026-11-01"}, "due_relative": {""}}, "2026-11-01"},
		{"blank date still today", url.Values{}, "2026-11-02"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := testHandler(t)
			pinClock(t, h, "2026-11-02T05:30:00Z")
			tc.values.Set("title", "Buy stamps")
			if rec := postForm(t, h, "/tasks/quick", tc.values); rec.Code != http.StatusSeeOther {
				t.Fatalf("status %d", rec.Code)
			}
			tasks, err := h.Service.Repo.ListTasks(false)
			if err != nil || len(tasks) != 1 || tasks[0].DueDate != tc.want {
				t.Fatalf("due = %#v, error %v; want %s", tasks, err, tc.want)
			}
		})
	}
}

// The launcher markup carries the relative intent the server resolves.
func TestLauncherFormCarriesRelativeIntent(t *testing.T) {
	h := testHandler(t)
	if body := getProjects(t, h, "/today"); !strings.Contains(body, `name="due_relative" value="today" data-quick-relative`) {
		t.Fatal("launcher capture form lacks due_relative")
	}
}

// c26: a dated save from a task's own page (no day marker) writes the exact
// selected date after the rollover change.
func TestUnmarkedTaskDetailSaveWritesSelectedDate(t *testing.T) {
	h := testHandler(t)
	task := models.Task{Title: "Daily stretch", DueDate: "2026-10-30", RepeatType: "daily"}
	if err := h.Service.Repo.CreateTask(&task); err != nil {
		t.Fatal(err)
	}
	pinClock(t, h, "2026-11-02T05:30:00Z")
	rec := postFormFrom(t, h, fmt.Sprintf("/tasks/%d/complete", task.ID), fmt.Sprintf("/tasks/%d", task.ID),
		url.Values{"occurrence_date": {"2026-10-31"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	completions, err := h.Service.Repo.TaskCompletionsBetween("2026-10-31", "2026-10-31")
	if err != nil || len(completions) != 1 {
		t.Fatalf("exact selected date not written: %v, error %v", completions, err)
	}
}
