package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// GYST-210: in summer Isha is just after local midnight. Between midnight and
// Dhuhr the Isha row, its tick and the "next prayer" belong to the evening
// before. Instants are pinned in UTC; Winnipeg is UTC-05 (CDT) in June and
// UTC-06 in January. With the default config 2026-06-21 Isha is 00:20 on 06-22.
const (
	ishaCarryBeforeIsha = "2026-06-22T05:05:00Z" // 00:05 CDT on 06-22
	ishaCarryAfterNoon  = "2026-06-22T19:00:00Z" // 14:00 CDT on 06-22
	winterAfterMidnight = "2027-01-16T06:30:00Z" // 00:30 CST
)

func ishaFormDate(t *testing.T, page string) string {
	t.Helper()
	m := regexp.MustCompile(`action="/trackers/prayer_isha/toggle">\s*<input type="hidden" name="log_date" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no Isha form on the page")
	}
	return m[1]
}

func ishaLogDates(t *testing.T, h *Handler) []string {
	t.Helper()
	items, err := h.Service.Repo.ListTrackerItems()
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, item := range items {
		if item.Key == "prayer_isha" {
			id = item.ID
		}
	}
	logs, err := h.Service.Repo.TrackerLogsBetween("2026-01-01", "2027-12-31")
	if err != nil {
		t.Fatal(err)
	}
	var dates []string
	for _, l := range logs {
		if l.TrackerItemID == id && l.Status == "done" {
			dates = append(dates, l.LogDate)
		}
	}
	return dates
}

func postTracker(t *testing.T, h *Handler, referer, date string, json bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/trackers/prayer_isha/toggle", strings.NewReader(url.Values{"log_date": {date}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "http://example.com"+referer)
	if json {
		req.Header.Set("X-Requested-With", "fetch")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// t3 and t4 (c2, c3): the Now block names Isha, the row and sheet carry the
// label and the right instant; Maghrib and winter Isha are untouched.
func TestTodayAfterMidnightIshaIsNextAndLabelled(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, ishaCarryBeforeIsha)
	page := getPage(t, h, "/today")
	for _, want := range []string{
		`data-next-prayer="2026-06-22T00:20:00-05:00"`,
		"12:20 AM · after midnight",
		`data-prayer-at="2026-06-22T00:20:00-05:00"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("Today at 00:05 lacks %q", want)
		}
	}
	if strings.Contains(page, "Isha tomorrow") {
		t.Fatal("Isha after midnight shown as tomorrow")
	}
	if n := strings.Count(page, "after midnight"); n != 3 {
		t.Fatalf("%d after-midnight labels (row, sheet, Now block), want 3", n)
	}

	pinClock(t, h, winterAfterMidnight)
	winter := getPage(t, h, "/today")
	if strings.Contains(winter, "after midnight") {
		t.Fatal("winter Isha carries the after-midnight label")
	}
}

// t8, t9 (c6): the Isha form posts last evening's date while the carry lasts
// and today's after Dhuhr; the tick from Today lands on that evening.
func TestIshaTickAfterMidnightBelongsToTheEvening(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, ishaCarryBeforeIsha)
	// /checklist has no prayer rows, so the Isha tick lives on Today only.
	if got := ishaFormDate(t, getPage(t, h, "/today")); got != "2026-06-21" {
		t.Fatalf("/today at 00:05 posts log_date %s, want 2026-06-21", got)
	}
	pinClock(t, h, "2026-06-22T08:00:00Z") // 03:00, after Fajr
	if got := ishaFormDate(t, getPage(t, h, "/today")); got != "2026-06-21" {
		t.Fatalf("03:00 posts log_date %s, want 2026-06-21", got)
	}
	pinClock(t, h, ishaCarryAfterNoon)
	if got := ishaFormDate(t, getPage(t, h, "/today")); got != "2026-06-22" {
		t.Fatalf("14:00 posts log_date %s, want 2026-06-22", got)
	}
	pinClock(t, h, winterAfterMidnight)
	if got := ishaFormDate(t, getPage(t, h, "/today")); got != "2027-01-16" {
		t.Fatalf("winter 00:30 posts log_date %s, want the calendar day", got)
	}

	for name, json := range map[string]bool{"form": false, "json": true} {
		h := testHandler(t)
		pinClock(t, h, ishaCarryBeforeIsha)
		rec := postTracker(t, h, "/today", "2026-06-21", json)
		if (json && rec.Code != http.StatusOK) || (!json && rec.Code != http.StatusSeeOther) {
			t.Fatalf("%s tick: status %d", name, rec.Code)
		}
		// A 303 alone proves nothing: the row must be the 06-21 one.
		if dates := ishaLogDates(t, h); len(dates) != 1 || dates[0] != "2026-06-21" {
			t.Fatalf("%s tick wrote Isha rows %v, want only 2026-06-21", name, dates)
		}
	}
}

// t10, t14 (GYST-209 kept): every other stale Today tick is still refused.
func TestStaleTodayTicksStillRefusedAroundIshaCarry(t *testing.T) {
	cases := []struct {
		name, instant, key, date string
	}{
		{"Fajr for yesterday", ishaCarryBeforeIsha, "prayer_fajr", "2026-06-21"},
		{"Isha two days back", ishaCarryBeforeIsha, "prayer_isha", "2026-06-20"},
		{"Isha yesterday after Dhuhr", ishaCarryAfterNoon, "prayer_isha", "2026-06-21"},
		{"winter Isha yesterday", winterAfterMidnight, "prayer_isha", "2027-01-15"},
	}
	for _, c := range cases {
		for _, json := range []bool{false, true} {
			h := testHandler(t)
			pinClock(t, h, c.instant)
			req := httptest.NewRequest(http.MethodPost, "/trackers/"+c.key+"/toggle", strings.NewReader(url.Values{"log_date": {c.date}}.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Referer", "http://example.com/today")
			if json {
				req.Header.Set("X-Requested-With", "fetch")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			want := http.StatusSeeOther
			if json {
				want = http.StatusConflict
			}
			if rec.Code != want {
				t.Fatalf("%s (json=%v): status %d, want %d", c.name, json, rec.Code, want)
			}
			logs, err := h.Service.Repo.TrackerLogsBetween("2026-01-01", "2027-12-31")
			if err != nil || len(logs) != 0 {
				t.Fatalf("%s wrote %v, error %v", c.name, logs, err)
			}
		}
	}
}

// Tech-review pin: the after-midnight carry changes the Isha row only. Scores
// from DailyMission (Dashboard, /health, /training) and the tick's JSON stay
// the calendar-day 06-22 values, and Today shows the same percentage.
func TestIshaCarryLeavesMissionScoresCalendarDay(t *testing.T) {
	h := testHandler(t)
	pinClock(t, h, ishaCarryBeforeIsha)
	fajr := httptest.NewRequest(http.MethodPost, "/trackers/prayer_fajr/toggle", strings.NewReader(url.Values{"log_date": {"2026-06-22"}}.Encode()))
	fajr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fajr.Header.Set("Referer", "http://example.com/today")
	fajr.Header.Set("X-Requested-With", "fetch")
	fajrRec := httptest.NewRecorder()
	h.ServeHTTP(fajrRec, fajr)
	if fajrRec.Code != http.StatusOK {
		t.Fatal("Fajr tick for today refused")
	}
	rec := postTracker(t, h, "/today", "2026-06-21", true)
	if rec.Code != http.StatusOK {
		t.Fatalf("Isha tick: %d", rec.Code)
	}
	var got struct{ Prayer, Deen int }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	mission, err := h.Service.DailyMission()
	if err != nil {
		t.Fatal(err)
	}
	if got.Prayer != 20 || mission.PrayerCompletion != 20 || got.Deen != mission.DeenCompletion {
		t.Fatalf("scores: JSON %+v, DailyMission prayer %d deen %d; want calendar-day 20%% (Fajr only)", got, mission.PrayerCompletion, mission.DeenCompletion)
	}
	if page := getPage(t, h, "/today"); !strings.Contains(page, `data-mission="prayer">20%`) {
		t.Fatal("Today's prayer percentage differs from the tick's JSON")
	}
}
