package secretary

import (
	"context"
	"time"
)

// StoredCalendar fills CalendarReader from the stored copy of the main account's
// primary calendar (GYST-270). It never calls a provider and never holds a
// credential: CalendarSource is a small interface that handlers adapt from the
// calendar sync, so this package still names no connector type.

// CalendarSource returns the stored events that overlap [from, to) and the time
// of the sync they came from, in one read. Titles are raw (up to 1 KiB).
type CalendarSource interface {
	Stored(ctx context.Context, from, to time.Time) ([]CalendarEvent, time.Time, error)
}

type storedCalendar struct {
	src CalendarSource
	loc *time.Location
}

// StoredCalendar returns the reader for a day's events in the application zone.
func StoredCalendar(src CalendarSource, loc *time.Location) CalendarReader {
	return storedCalendar{src: src, loc: loc}
}

// Events reads the local day's midnight to midnight. Each raw title goes through
// the Guard as its own row, before Clean shortens it (doc.go): a hit drops that
// event and is counted, never shown.
func (r storedCalendar) Events(day Day) (CalendarSnapshot, error) {
	start, err := time.ParseInLocation("2006-01-02", day.Date, r.loc)
	if err != nil {
		return CalendarSnapshot{}, errInvalidInput
	}
	y, m, d := start.Date()
	end := time.Date(y, m, d+1, 0, 0, 0, 0, r.loc)
	events, syncedAt, err := r.src.Stored(context.Background(), start, end)
	if err != nil {
		return CalendarSnapshot{}, err
	}
	snap := CalendarSnapshot{SyncedAt: syncedAt, Events: make([]CalendarEvent, 0, len(events))}
	for _, e := range events {
		if Guard(e.Title) {
			snap.Hidden++
			continue
		}
		snap.Events = append(snap.Events, e)
	}
	return snap, nil
}

// StoredCalendarSyncer is the calendar slot of the freshness check. It has no
// Sync: a turn never starts a provider read, so the freshness lines are right
// (connected, as_of) and nothing is fetched during a turn (c11).
func StoredCalendarSyncer(src CalendarSource, connected func() bool) Syncer {
	return Syncer{
		Connected: connected,
		LastSync: func() (time.Time, error) {
			// An empty window: only the synced-at is wanted, so no event is read
			// and no clock is needed.
			_, at, err := src.Stored(context.Background(), time.Time{}, time.Time{})
			return at, err
		},
	}
}
