// Package clock is the one source of "now" and of the application's local
// calendar day (GYST-VN-003).
//
// Rules:
//   - Instants (sessions, sync times, completed_at, ...) are absolute and are
//     stored in UTC. Take them from Clock.Now().
//   - Calendar days (task occurrences, tracker log dates, prayer day, Health
//     day, quick capture, ...) are YYYY-MM-DD dates in the application
//     timezone. Derive them from Clock.Today(), Clock.TodayString() or
//     Clock.DateOf(). Never take a day straight from a raw time.Now().
//
// The application timezone comes from GYST_TIMEZONE and defaults to
// America/Winnipeg. Zones come only from GYST's pinned IANA database
// (internal/tzdb, Issue #193), never from the host's /usr/share/zoneinfo,
// $ZONEINFO or the Go toolchain's copy, so every machine computes the same
// local days and the binary needs no zone files in its container image.
package clock

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"lifeops-tracker/internal/tzdb"
)

// DefaultTimezone is the application timezone when GYST_TIMEZONE is unset.
const DefaultTimezone = "America/Winnipeg"

var defaultLocation = mustLoad(DefaultTimezone)

func mustLoad(name string) *time.Location {
	location, err := tzdb.Load(name)
	if err != nil {
		panic(fmt.Sprintf("clock: load %s: %v", name, err))
	}
	return location
}

// Clock supplies instants and the application's local calendar day.
//
// Now is a field so tests can pin it. Loc is the application timezone; nil
// means DefaultTimezone.
type Clock struct {
	Now func() time.Time
	Loc *time.Location
}

// System returns the production clock in the default application timezone.
func System() Clock {
	return Clock{Now: time.Now, Loc: defaultLocation}
}

// Load resolves the configured application timezone. An empty name means
// DefaultTimezone; any other name must be a zone in the pinned IANA database
// (tzdb.Version()). "Local" is rejected because it would make the result
// depend on the process zone.
func Load(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return defaultLocation, nil
	}
	if name == "Local" {
		return nil, fmt.Errorf("invalid GYST_TIMEZONE %q: use an IANA zone name such as %s", name, DefaultTimezone)
	}
	location, err := tzdb.Load(name)
	if err != nil {
		return nil, fmt.Errorf("invalid GYST_TIMEZONE %q: %w", name, err)
	}
	return location, nil
}

// Location is the application timezone.
func (c Clock) Location() *time.Location {
	if c.Loc == nil {
		return defaultLocation
	}
	return c.Loc
}

// Today is 00:00 of the current local calendar day, in the application
// timezone. The value is only ever used for civil-date arithmetic (AddDate,
// Weekday, Year/Month/Day) and leaves the process as a YYYY-MM-DD string.
// America/Winnipeg's clock changes were at 02:00 (the last on 2026-03-08,
// before permanent UTC-05), so local midnight always exists.
func (c Clock) Today() time.Time {
	local := c.Now().In(c.Location())
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, c.Location())
}

// TodayString is Today as YYYY-MM-DD.
func (c Clock) TodayString() string {
	return c.Today().Format(DateLayout)
}

// InLocal shows an instant in the application timezone, for display only.
func (c Clock) InLocal(t time.Time) time.Time {
	return t.In(c.Location())
}

// DateOf is the local calendar day of an instant, as YYYY-MM-DD.
func (c Clock) DateOf(t time.Time) string {
	return t.In(c.Location()).Format(DateLayout)
}

// DayEnd is the instant a local calendar day (YYYY-MM-DD) ends: 00:00 of the
// next day in the application timezone, in UTC. A browser compares it with
// its own clock, so the device's possibly stale zone rules never decide
// GYST's day (Issue #193).
func (c Clock) DayEnd(day string) (time.Time, error) {
	if _, err := ParseLocalDate(day); err != nil {
		return time.Time{}, err
	}
	start, err := time.ParseInLocation(DateLayout, day, c.Location())
	if err != nil {
		return time.Time{}, err
	}
	return start.AddDate(0, 0, 1).UTC(), nil
}

// DateLayout is the canonical stored calendar-day format.
const DateLayout = "2006-01-02"

// ParseLocalDate accepts only a canonical, valid YYYY-MM-DD date (for example
// it rejects 2026-2-3, 2026-02-30 and 0000-01-01) and returns it unchanged.
func ParseLocalDate(value string) (string, error) {
	parsed, err := time.Parse(DateLayout, value)
	if err != nil || parsed.Format(DateLayout) != value || parsed.Year() < 1 {
		return "", fmt.Errorf("date must be YYYY-MM-DD")
	}
	return value, nil
}

// ClockLayout is the canonical stored time-of-day format.
const ClockLayout = "15:04"

// ParseLocalClock accepts only an exact HH:MM time (00:00-23:59, two-digit
// fields, no padding or trailing text) and returns it unchanged. The round
// trip rejects what the layout alone would take, such as 9:00.
func ParseLocalClock(value string) (string, error) {
	parsed, err := time.Parse(ClockLayout, value)
	if err != nil || parsed.Format(ClockLayout) != value {
		return "", fmt.Errorf("time must be HH:MM")
	}
	return value, nil
}

// Block time errors. Their text is safe to show: it names the field and never
// contains the value that was sent.
var (
	ErrBadStartTime    = errors.New("start_time must be a valid HH:MM time")
	ErrBadEndTime      = errors.New("end_time must be a valid HH:MM time")
	ErrEndWithoutBeg   = errors.New("end_time needs a start_time")
	ErrEndNotAfter     = errors.New("end_time must be after start_time; a block cannot run past midnight")
	ErrNoTimeLeftToday = errors.New("start_time leaves no time before midnight; set an earlier start")
)

// BlockEnd is the one rule for a block's times, shared by the form handler,
// the repository guard and the calendar feed so they cannot drift. Times are
// same-day HH:MM, so "past midnight" can only show up as an end at or before
// the start. It returns the effective end: the given end, or start+1h cut at
// 23:59 when none is given. Both empty returns "".
func BlockEnd(start, end string) (string, error) {
	if start == "" && end == "" {
		return "", nil
	}
	if start == "" {
		return "", ErrEndWithoutBeg
	}
	if _, err := ParseLocalClock(start); err != nil {
		return "", ErrBadStartTime
	}
	if end == "" {
		t, _ := time.Parse(ClockLayout, start)
		eff := t.Add(time.Hour)
		out := "23:59"
		if eff.Day() == t.Day() {
			out = eff.Format(ClockLayout)
		}
		if out <= start {
			return "", ErrNoTimeLeftToday
		}
		return out, nil
	}
	if _, err := ParseLocalClock(end); err != nil {
		return "", ErrBadEndTime
	}
	if end <= start {
		return "", ErrEndNotAfter
	}
	return end, nil
}
