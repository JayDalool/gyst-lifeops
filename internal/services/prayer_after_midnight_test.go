package services

import (
	"testing"
	"time"
)

// t2 (c2): between midnight and a summer Isha, Isha is the next prayer and not
// "tomorrow"; once it passes, Fajr is next. 2026-06-21 Isha is 00:20 on 06-22.
func TestNextPrayerIshaAfterMidnight(t *testing.T) {
	t.Parallel()
	service := testService(t)
	cases := []struct {
		now, name, at string
		tomorrow      bool
	}{
		{"2026-06-22 00:05", "Isha", "2026-06-22 00:20", false},
		{"2026-06-22 00:21", "Fajr", "2026-06-22 02:42", false},
		{"2026-06-21 23:30", "Isha", "2026-06-22 00:20", false},
	}
	for _, c := range cases {
		now := winnipegTime(t, c.now)
		next, err := service.NextPrayer(now)
		if err != nil {
			t.Fatal(err)
		}
		if next.Prayer.Name != c.name || next.Tomorrow != c.tomorrow || next.Prayer.At.Format("2006-01-02 15:04") != c.at {
			t.Fatalf("%s: next = %s at %s tomorrow=%v", c.now, next.Prayer.Name, next.Prayer.At, next.Tomorrow)
		}
		if c.name == "Isha" && !next.Prayer.NextDay {
			t.Fatalf("%s: Isha not marked after midnight", c.now)
		}
	}
	// Winter is unchanged: after Isha it rolls to tomorrow's Fajr.
	next, err := service.NextPrayer(winnipegTime(t, "2026-12-10 23:30"))
	if err != nil || next.Prayer.Name != "Fajr" || !next.Tomorrow {
		t.Fatalf("winter after Isha: %#v %v", next, err)
	}
}

// t11: with Isha +120 and Fajr -120 yesterday's Isha (02:20) comes after
// today's Fajr (00:42); next prayer at 01:00 is still that Isha.
func TestNextPrayerWideAdjustmentsAndCarryWindow(t *testing.T) {
	t.Parallel()
	service := testService(t)
	for key, value := range map[string]string{"prayer.adjust.isha": "120", "prayer.adjust.fajr": "-120"} {
		if err := service.Repo.SetSetting(key, value); err != nil {
			t.Fatal(err)
		}
	}
	next, err := service.NextPrayer(winnipegTime(t, "2026-06-22 01:00"))
	if err != nil || next.Prayer.Name != "Isha" || next.Prayer.At.Format("15:04") != "02:20" {
		t.Fatalf("01:00 next = %#v %v", next.Prayer, err)
	}
	for _, at := range []string{"2026-06-22 01:00", "2026-06-22 03:00"} {
		carry, ok, err := service.IshaCarry(winnipegTime(t, at))
		if err != nil || !ok || carry.Date != "2026-06-21" {
			t.Fatalf("%s carry = %#v %v %v", at, carry, ok, err)
		}
	}
	if _, ok, _ := service.IshaCarry(winnipegTime(t, "2026-06-22 14:00")); ok {
		t.Fatal("carry still on after Dhuhr")
	}
}

// t13: yesterday is the calendar day before, also on a DST-change day.
func TestYesterdayOnDSTChangeDay(t *testing.T) {
	t.Parallel()
	service := testService(t)
	loc := service.Location()
	// 2026-03-08 spring forward in a zone with DST (the app zone has none since
	// 2026, so this pins the rule with the zone as configured and a DST zone).
	for _, c := range []struct{ now, want string }{
		{"2025-11-02 00:30", "2025-11-01"}, // fall back day
		{"2025-03-09 00:30", "2025-03-08"}, // spring forward day
		{"2025-11-03 00:30", "2025-11-02"}, // the day after a 25 h day
		{"2025-03-10 00:30", "2025-03-09"}, // after a 23 h day: now minus 24 h is 03-08
	} {
		now := winnipegTime(t, c.now)
		y, m, d := yesterdayOf(now, loc)
		if got := time.Date(y, m, d, 0, 0, 0, 0, loc).Format("2006-01-02"); got != c.want {
			t.Fatalf("yesterday of %s = %s, want %s", c.now, got, c.want)
		}
	}
}

// c3: only a time on a later day is "after midnight"; a Fajr pulled before the
// schedule's own midnight is not.
func TestFajrBeforeMidnightIsNotNextDay(t *testing.T) {
	t.Parallel()
	service := testService(t)
	config, err := service.PrayerConfig()
	if err != nil {
		t.Fatal(err)
	}
	config.Adjustments["fajr"] = -200 // 02:42 becomes 23:22 the evening before
	schedule := prayerSchedule(config, service.Location(), 2026, time.June, 22)
	fajr := schedule.Times[0]
	if fajr.At.Format("2006-01-02") != "2026-06-21" || fajr.NextDay {
		t.Fatalf("Fajr at %s NextDay=%v, want the day before and not after midnight", fajr.At, fajr.NextDay)
	}
	if fajr.Display() != fajr.Time {
		t.Fatalf("Fajr shown as %q", fajr.Display())
	}
}
