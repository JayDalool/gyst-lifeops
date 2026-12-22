package secretary_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// A stored copy as the syncer would return it; the source only sees the day.
type fakeSource struct {
	events []secretary.CalendarEvent
	at     time.Time
	err    error
	asked  [][2]time.Time
}

func (f *fakeSource) Stored(_ context.Context, from, to time.Time) ([]secretary.CalendarEvent, time.Time, error) {
	f.asked = append(f.asked, [2]time.Time{from, to})
	if f.err != nil {
		return nil, time.Time{}, f.err
	}
	return f.events, f.at, nil
}

// GYST-270: connected with a stored copy gives the day's events and as_of = the
// synced-at of the same read; connected but never synced is stale with no events;
// not connected (a nil reader) says connected:false; a title that trips the Guard
// raw is dropped and counted hidden, never shown.
func TestStoredCalendarFillsTheBrief(t *testing.T) {
	e := secretarytest.New(t)
	loc := e.Svc.Location()
	now := e.Svc.Now()
	day0 := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	at := func(h int) time.Time { return day0.Add(time.Duration(h) * time.Hour) }
	secret := "pin: 4821 cvv 123 4111 1111 1111 1111" // a card number a title must never carry to the model

	t.Run("connected with a stored copy", func(t *testing.T) {
		src := &fakeSource{at: now.Add(-5 * time.Minute), events: []secretary.CalendarEvent{
			{Start: at(9), End: at(10), Busy: true, Title: "Fictional planning"},
			{Start: at(11), End: at(12), Busy: false, Title: secret},
			{Start: at(13), End: at(14), Busy: true, Title: "Fictional lunch"},
		}}
		cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, secretary.StoredCalendar(src, loc))
		raw, m := build(t, cat, "today")
		ca := m["calendar"].(map[string]any)
		if ca["connected"] != true || ca["stale"] != false || ca["total"].(float64) != 2 || ca["hidden_sensitive"].(float64) != 1 {
			t.Fatalf("calendar %v", ca)
		}
		if ca["as_of"] != now.Add(-5*time.Minute).In(loc).Format("2006-01-02T15:04") {
			t.Errorf("as_of %v", ca["as_of"])
		}
		if strings.Contains(string(raw), "4111") || strings.Contains(string(raw), "cvv") {
			t.Errorf("a guarded title reached the brief: %s", raw)
		}
		if !cat.Tainted() {
			t.Error("calendar titles must taint the turn")
		}
		// The source is asked for the local day, midnight to midnight.
		if got := src.asked[0]; !got[0].Equal(day0) || !got[1].Equal(day0.AddDate(0, 0, 1)) {
			t.Errorf("asked %v", got)
		}
	})
	t.Run("connected, never synced", func(t *testing.T) {
		cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, secretary.StoredCalendar(&fakeSource{}, loc))
		_, m := build(t, cat, "today")
		ca := m["calendar"].(map[string]any)
		if ca["connected"] != true || ca["stale"] != true || ca["as_of"] != nil || len(ca["events"].([]any)) != 0 {
			t.Errorf("calendar %v", ca)
		}
	})
	t.Run("a copy older than 15 minutes is stale", func(t *testing.T) {
		cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, secretary.StoredCalendar(&fakeSource{at: now.Add(-20 * time.Minute)}, loc))
		_, m := build(t, cat, "today")
		if m["calendar"].(map[string]any)["stale"] != true {
			t.Errorf("calendar %v", m["calendar"])
		}
	})
	t.Run("not connected", func(t *testing.T) {
		cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, nil)
		_, m := build(t, cat, "today")
		ca := m["calendar"].(map[string]any)
		if ca["connected"] != false || ca["stale"] != true {
			t.Errorf("calendar %v", ca)
		}
	})
	t.Run("a read that fails says connected and unavailable", func(t *testing.T) {
		cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, secretary.StoredCalendar(&fakeSource{err: errors.New("db text that must not show")}, loc))
		raw, m := build(t, cat, "today")
		if ca := m["calendar"].(map[string]any); ca["connected"] != true || ca["stale"] != true {
			t.Errorf("calendar %v", ca)
		}
		if strings.Contains(string(raw), "db text") {
			t.Error("the read error reached the brief")
		}
	})
}

// A turn never syncs the calendar: the slot has Connected and LastSync only, and
// a stale copy is reported stale, not refreshed.
func TestCalendarSlotHasNoSyncAndAnAskStartsNoRead(t *testing.T) {
	e := secretarytest.New(t)
	loc := e.Svc.Location()
	src := &fakeSource{at: e.Svc.Now().Add(-time.Hour)}
	slot := secretary.StoredCalendarSyncer(src, func() bool { return true })
	if slot.Sync != nil || slot.Connected == nil || slot.LastSync == nil {
		t.Fatalf("slot %+v", slot)
	}
	cat, err := secretary.New(secretary.Deps{Service: e.Svc, Health: secretarytest.FakeHealth{}, Calendar: secretary.StoredCalendar(src, loc),
		Syncers: map[string]secretary.Syncer{secretary.SourceCalendar: slot}, Budget: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Wait)
	calls := len(src.asked)
	out, err := secretarytest.Run(t, cat, "get_day_brief", `{}`)
	if err != nil || !strings.Contains(out, `"connected":true`) {
		t.Fatalf("%v %s", err, out)
	}
	cat.Wait()
	// The only reads are the brief's own reads of the stored copy and the slot's
	// LastSync look; there is no Sync to call, so nothing else can run.
	if len(src.asked) == calls {
		t.Error("the brief did not read the stored copy")
	}
	f := cat.Freshness().Peek(secretary.SourceCalendar)
	if !f.Connected || !f.Stale || f.AsOf.IsZero() {
		t.Errorf("freshness %+v", f)
	}
}
