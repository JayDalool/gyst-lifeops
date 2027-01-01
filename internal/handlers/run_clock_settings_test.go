package handlers

import (
	"context"
	"strings"
	"testing"
	"time"
)

// GYST-202 B12: the Settings Data card shows the running-time counter, when it
// last moved, and a warning when it stood still for a day or can't be read. The
// counter's monotonic reading is a fake; the dates are synthetic.
func TestSettingsRunClockRow(t *testing.T) {
	h, d, c := jobsHandler(t)
	now := time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC)
	h.Service.Now = func() time.Time { return now }
	h.Service.Loc = time.FixedZone("test", -6*3600)
	row := func() string {
		s := jobsReq(t, h, c, "GET", "/settings").Body.String()
		i := strings.Index(s, `id="run-clock-status"`)
		if i < 0 {
			t.Fatal("no running-time row on Settings")
		}
		end := strings.Index(s[i:], "</div>\n  </div>")
		if end < 0 {
			t.Fatal("running-time row not closed")
		}
		return s[i : i+end]
	}
	want := func(r string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(r, p) {
				t.Fatalf("row lacks %q:\n%s", p, r)
			}
		}
	}

	// No counter wired: not readable, never shown as healthy.
	want(row(), "<strong>Not readable.</strong>", "The count could not be read at the last check.")
	// GYST-369 L4: the row comes from the last tick while the prune reads the database itself, so it must not promise what the prune does.
	if strings.Contains(row(), "No audit history is deleted") {
		t.Fatal("the not-readable line makes a promise about deletion that the last tick cannot know")
	}

	var mono time.Duration
	k := h.Service.Repo.NewRunClock(func() time.Duration { return mono })
	h.Service.RunClock = k
	tickAt := func(step time.Duration) {
		t.Helper()
		mono += step
		if err := k.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	tickAt(0) // the start tick: a baseline only
	r := row()
	want(r, "Counted: <strong>0 minutes</strong>", "Not moved yet since the app started.")
	if strings.Contains(r, "Stopped") {
		t.Fatalf("a fresh counter is shown as stopped:\n%s", r)
	}

	tickAt(5 * time.Minute)
	want(row(), "Counted: <strong>5 minutes</strong>", "Last moved Nov 5, 2026, 12:00 PM.")

	// A day of running time with no growth (every tick fails to count, or none
	// runs): the warning shows, and the last move stays where it was.
	mono += 25 * time.Hour
	want(row(), "<strong>Stopped:</strong> it has not moved for a day", "Last moved Nov 4, 2026, 11:00 AM.")

	// It moves again: the warning goes. One tick adds at most 15 minutes (the
	// cap), whatever time passed.
	tickAt(5 * time.Minute)
	if r := row(); strings.Contains(r, "Stopped") || !strings.Contains(r, "Counted: <strong>20 minutes</strong>") {
		t.Fatalf("after a new move:\n%s", r)
	}

	// The counter can't be read: not readable, no error text on the page.
	if _, err := d.Exec(`ALTER TABLE run_clock RENAME TO run_clock_gone`); err != nil {
		t.Fatal(err)
	}
	mono += 5 * time.Minute
	if err := k.Tick(context.Background()); err == nil {
		t.Fatal("a tick without the counter table succeeded")
	}
	r = row()
	want(r, "<strong>Not readable.</strong>")
	if strings.Contains(r, "run_clock") || strings.Contains(r, "no such table") {
		t.Fatalf("error text on the page:\n%s", r)
	}
}

func TestCountedText(t *testing.T) {
	for sec, want := range map[int64]string{
		0:                   "0 minutes",
		60:                  "1 minute",
		3600 + 120:          "1 hour, 2 minutes",
		86400:               "1 day, 0 hours",
		358*86400 + 3*3600:  "358 days, 3 hours",
		2*86400 + 3600 + 59: "2 days, 1 hour",
	} {
		if got := countedText(sec); got != want {
			t.Errorf("countedText(%d) = %q, want %q", sec, got, want)
		}
	}
}
