package repository

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
)

func newCalendarStore(t *testing.T) (*CalendarStore, func(q string, args ...any) int) {
	t.Helper()
	d, err := db.OpenSync(filepath.Join(t.TempDir(), "sync.db"), filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	count := func(q string, args ...any) int {
		var n int
		if err := d.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	return NewCalendarStore(d), count
}

var t0 = time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)

func row(id string, start time.Time, mins int, title string) CalendarRow {
	return CalendarRow{ID: id, Start: start, End: start.Add(time.Duration(mins) * time.Minute), Busy: true, Title: title}
}

// Only id, start, end, all_day, busy and title are stored, and a second sync of
// the same answer leaves the same rows.
func TestCalendarStoreKeepsOnlyTheAllowedFields(t *testing.T) {
	s, count := newCalendarStore(t)
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info('calendar_events') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		cols = append(cols, n)
	}
	rows.Close()
	if got := strings.Join(cols, ","); got != "integration,account_ref,event_id,starts_at,ends_at,all_day,busy,title" {
		t.Errorf("columns %s", got)
	}
	_ = count
}

func TestReplaceWindowIsIdempotent(t *testing.T) {
	ctx := context.Background()
	s, count := newCalendarStore(t)
	a := []CalendarRow{row("e1", t0, 30, "Fictional standup"), row("e2", t0.Add(time.Hour), 60, "Fictional review")}
	for i := 0; i < 2; i++ {
		if err := s.ReplaceWindow(ctx, "google_calendar", "ref-a", a, t0); err != nil {
			t.Fatal(err)
		}
		if n := count(`SELECT count(*) FROM calendar_events`); n != 2 {
			t.Fatalf("round %d: %d rows", i, n)
		}
	}
	// An event Google no longer returns is gone; another account is untouched.
	if err := s.ReplaceWindow(ctx, "google_calendar", "ref-b", a[:1], t0); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceWindow(ctx, "google_calendar", "ref-a", a[1:], t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM calendar_events WHERE account_ref = 'ref-a'`); n != 1 {
		t.Errorf("ref-a has %d rows", n)
	}
	if n := count(`SELECT count(*) FROM calendar_events WHERE account_ref = 'ref-b'`); n != 1 {
		t.Errorf("ref-b has %d rows", n)
	}
}

// A failed write keeps the old rows and the old synced-at (one transaction).
func TestFailedReplaceKeepsOldRowsAndSyncedAt(t *testing.T) {
	ctx := context.Background()
	s, count := newCalendarStore(t)
	if err := s.ReplaceWindow(ctx, "google_calendar", "ref-a", []CalendarRow{row("e1", t0, 30, "Old")}, t0); err != nil {
		t.Fatal(err)
	}
	// The CHECK allows 1 KiB of title: this row fails the transaction.
	bad := []CalendarRow{row("n1", t0, 30, "New"), row("n2", t0, 30, strings.Repeat("x", 1025))}
	if err := s.ReplaceWindow(ctx, "google_calendar", "ref-a", bad, t0.Add(time.Hour)); err == nil {
		t.Fatal("an oversize title was stored")
	}
	got, at, err := s.Day(ctx, "google_calendar", "ref-a", t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil || len(got) != 1 || got[0].ID != "e1" || !at.Equal(t0) {
		t.Fatalf("after a failed replace: %v %v %v", got, at, err)
	}
	_ = count
}

// Day returns one account's events that overlap the day plus the synced-at of the
// same read; another ref's rows never come back; never synced is the zero time.
func TestCalendarStoreDay(t *testing.T) {
	ctx := context.Background()
	s, _ := newCalendarStore(t)
	day := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC) // local midnight in a UTC-6 zone
	end := day.Add(24 * time.Hour)
	if got, at, err := s.Day(ctx, "google_calendar", "ref-a", day, end); err != nil || len(got) != 0 || !at.IsZero() {
		t.Fatalf("never synced: %v %v %v", got, at, err)
	}
	rows := []CalendarRow{
		row("before", day.Add(-2*time.Hour), 60, "ends before"),
		row("overnight", day.Add(-time.Hour), 120, "crosses midnight in"),
		row("inside", day.Add(2*time.Hour), 30, "inside"),
		row("after", end, 30, "starts at the end"),
		{ID: "allday", Start: day, End: end, AllDay: true, Busy: false, Title: "all day"},
	}
	if err := s.ReplaceWindow(ctx, "google_calendar", "ref-a", rows, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceWindow(ctx, "google_calendar", "ref-old", rows, t0); err != nil {
		t.Fatal(err)
	}
	got, at, err := s.Day(ctx, "google_calendar", "ref-a", day, end)
	if err != nil || !at.Equal(t0) {
		t.Fatalf("%v %v", at, err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "overnight,allday,inside" {
		t.Errorf("ids %v", ids)
	}
	if got[1].Busy || !got[1].AllDay {
		t.Errorf("all-day flags %+v", got[1])
	}
}

func TestCalendarStorePurges(t *testing.T) {
	ctx := context.Background()
	s, count := newCalendarStore(t)
	for _, ref := range []string{"ref-a", "ref-b"} {
		if err := s.ReplaceWindow(ctx, "google_calendar", ref, []CalendarRow{row("e", t0, 30, "x")}, t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ReplaceWindow(ctx, "google_mail_demo", "ref-c", []CalendarRow{row("e", t0, 30, "x")}, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeAccount(ctx, "google_calendar", "ref-a"); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM calendar_events`) + count(`SELECT count(*) FROM calendar_sync`); n != 4 {
		t.Errorf("after one account: %d rows", n)
	}
	keys, err := s.Keys(ctx)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys %v %v", keys, err)
	}
	if err := s.PurgeIntegration(ctx, "google_calendar"); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM calendar_events WHERE integration = 'google_calendar'`) + count(`SELECT count(*) FROM calendar_sync WHERE integration = 'google_calendar'`); n != 0 {
		t.Errorf("after the integration: %d rows", n)
	}
	if n := count(`SELECT count(*) FROM calendar_events`); n != 1 {
		t.Errorf("another integration lost its rows: %d", n)
	}
}
