package services

import (
	"testing"
	"time"
)

// GYST-213: Feb 29 without a year must not roll to March 1 in a non-leap year,
// on either caller (roadmap import and AI plan import both use parseFlexibleDate).
func TestParseFlexibleDateRefusesFeb29InNonLeapYear(t *testing.T) {
	cases := []struct {
		name  string
		value string
		today time.Time
		want  string
	}{
		{"Feb 29 in 2026 refused", "Feb 29", time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), ""},
		{"2/29 in 2026 refused", "2/29", time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), ""},
		{"Feb 29 in 2028 accepted", "Feb 29", time.Date(2028, 6, 1, 0, 0, 0, 0, time.UTC), "2028-02-29"},
		{"2/29 in 2028 accepted", "2/29", time.Date(2028, 6, 1, 0, 0, 0, 0, time.UTC), "2028-02-29"},
		{"Feb 28 in 2026 accepted", "Feb 28", time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), "2026-02-28"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseFlexibleDate(c.value, c.today); got != c.want {
				t.Fatalf("parseFlexibleDate(%q, %v) = %q, want %q", c.value, c.today.Year(), got, c.want)
			}
		})
	}
}
