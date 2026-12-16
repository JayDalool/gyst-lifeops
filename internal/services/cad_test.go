package services

import (
	"math"
	"testing"
	"time"
)

var cadNow = time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

func TestFormatCADConvertsAtTheDatedRate(t *testing.T) {
	got, ok := FormatCAD(10_000_000, 1.5, "2026-11-27", cadNow)
	if !ok || got != "C$15.00" {
		t.Fatalf("got %q %v", got, ok)
	}
	if got, ok := FormatCAD(0, USDCADRate, USDCADRateDate, cadNow); !ok || got != "C$0.00" {
		t.Fatalf("zero spend = %q %v", got, ok)
	}
	// Today's date is allowed.
	if _, ok := FormatCAD(1, 1.4, "2026-12-13", cadNow); !ok {
		t.Fatal("a rate dated today was refused")
	}
}

func TestFormatCADFailureCasesShowNothing(t *testing.T) {
	cases := map[string]struct {
		rate float64
		date string
	}{
		"zero":     {0, "2026-11-27"},
		"negative": {-1.4, "2026-11-27"},
		"NaN":      {math.NaN(), "2026-11-27"},
		"Inf":      {math.Inf(1), "2026-11-27"},
		"future":   {1.4, "2026-12-14"},
		"no date":  {1.4, ""},
		"bad date": {1.4, "27/11/2026"},
	}
	for name, c := range cases {
		if got, ok := FormatCAD(5_000_000, c.rate, c.date, cadNow); ok || got != "" {
			t.Errorf("%s: got %q %v, want not shown", name, got, ok)
		}
	}
}

func TestFormatUSDRoundsToCents(t *testing.T) {
	for micro, want := range map[int64]string{0: "US$0.00", 15_000_000: "US$15.00", 1_234_567: "US$1.23", 1_235_000: "US$1.24", 8_000_000: "US$8.00"} {
		if got := FormatUSD(micro); got != want {
			t.Errorf("FormatUSD(%d) = %q, want %q", micro, got, want)
		}
	}
}

func TestCADRateStaleAfterNinetyDays(t *testing.T) {
	for date, want := range map[string]bool{
		"2026-12-13": false, "2026-11-27": false, "2026-09-14": false, // 90 days
		"2026-09-13": true, "2025-01-01": true, "": true, "bad": true,
	} {
		if got := CADRateStale(date, cadNow); got != want {
			t.Errorf("CADRateStale(%q) = %v, want %v", date, got, want)
		}
	}
}
