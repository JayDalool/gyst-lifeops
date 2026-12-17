package services

import (
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/models"
)

// GYST-213: the feed leaves out events with a bad date; progress ignores a bad
// stored due date. Nothing stored is changed.

func TestBuildICSSkipsBadDatedEvents(t *testing.T) {
	events := []CalendarEvent{
		{UID: "good", Summary: "Good", Date: "2026-09-01"},
		{UID: "malformed", Summary: "M", Date: "2026-02-30"},
		{UID: "inject", Summary: "I", Date: "2026-09-01\r\nBEGIN:VEVENT\r\nSUMMARY:Injected"},
		{UID: "overflow", Summary: "O", Date: "9999-12-31"},
		{UID: "year0", Summary: "Z", Date: "0000-01-01"},
		{UID: "timedbad", Summary: "T", Date: "x", StartTime: "09:00"},
	}
	out := BuildICS(events, "", time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC), "UTC")
	if !strings.Contains(out, "UID:good") {
		t.Fatalf("good event missing:\n%s", out)
	}
	for _, bad := range []string{"malformed", "inject", "overflow", "year0", "timedbad", "Injected"} {
		if strings.Contains(out, bad) {
			t.Fatalf("%q reached the feed:\n%s", bad, out)
		}
	}
	if strings.Count(out, "BEGIN:VEVENT") != 1 {
		t.Fatalf("events = %d", strings.Count(out, "BEGIN:VEVENT"))
	}
}

func TestDecorateCourseIgnoresBadDueDateForNextDeadline(t *testing.T) {
	blocks := []models.LearningBlock{
		{Title: "bad", Status: "pending", DueDate: "0000-01-01"},
		{Title: "bad2", Status: "pending", DueDate: "2026-02-30"},
		{Title: "real", Status: "pending", DueDate: "2026-09-10"},
	}
	cw := decorateCourse(models.Course{Name: "C"}, blocks)
	if !cw.HasNextDeadline || cw.NextDeadline.Title != "real" {
		t.Fatalf("next deadline = %#v", cw.NextDeadline)
	}
	cw = decorateCourse(models.Course{Name: "C"}, blocks[:2])
	if cw.HasNextDeadline {
		t.Fatalf("a bad date became a deadline: %#v", cw.NextDeadline)
	}
	if !cw.HasNextBlock || cw.BlockCount != 2 {
		t.Fatalf("block counts changed: %#v", cw)
	}
}
