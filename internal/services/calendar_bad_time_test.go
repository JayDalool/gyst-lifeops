package services

import (
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/models"
)

// GYST-254: stored block or reminder times that break the rule never reach the
// feed, and the feed stays valid. Data is synthetic.
func TestFeedLeavesOutBadStoredBlockTimes(t *testing.T) {
	mk := func(id, start, end string) models.LearningBlock {
		return models.LearningBlock{UUID: id, Title: id, BlockType: "lesson", DueDate: "2026-09-01", StartTime: start, EndTime: end}
	}
	blocks := []models.LearningBlock{
		mk("good", "14:00", "15:30"),
		mk("hi", "25:99", ""),
		mk("word", "nope", "nah"),
		mk("crlf", "14:00\r\nX-INJECT:1", ""),
		mk("rev", "15:00", "14:00"),
		mk("same", "14:00", "14:00"),
		mk("noStart", "", "15:00"),
		mk("late", "23:59", ""),
		mk("near", "23:58", ""),
	}
	out := BuildICS(courseBlockEvents(blocks), "", time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC), "UTC")
	for _, bad := range []string{"block-hi@", "block-word@", "block-crlf@", "block-rev@", "block-same@", "block-noStart@", "block-late@", "X-INJECT"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q reached the feed:\n%s", bad, out)
		}
	}
	for _, want := range []string{"block-good@", "DTSTART:20260901T140000", "DTEND:20260901T153000", "block-near@", "DTSTART:20260901T235800", "DTEND:20260901T235900"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing:\n%s", want, out)
		}
	}
	if !strings.HasSuffix(strings.TrimRight(out, "\r\n"), "END:VCALENDAR") {
		t.Errorf("feed does not end with END:VCALENDAR")
	}
}

func TestBuildICSFormatGuardAndReminders(t *testing.T) {
	events := []CalendarEvent{
		{UID: "late", Summary: "Late reminder", Date: "2026-09-01", StartTime: "23:59"},
		{UID: "crlf", Summary: "Bad reminder", Date: "2026-09-01", StartTime: "09:00\r\nX-INJECT:1"},
		{UID: "ok", Summary: "Ok", Date: "2026-09-01", StartTime: "09:00"},
	}
	out := BuildICS(events, "", time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC), "UTC")
	if !strings.Contains(out, "UID:late") || !strings.Contains(out, "UID:ok") {
		t.Errorf("valid reminders missing:\n%s", out)
	}
	if strings.Contains(out, "UID:crlf") || strings.Contains(out, "X-INJECT") {
		t.Errorf("bad reminder reached the feed:\n%s", out)
	}
	if !strings.HasSuffix(strings.TrimRight(out, "\r\n"), "END:VCALENDAR") {
		t.Errorf("feed does not end with END:VCALENDAR")
	}
}
