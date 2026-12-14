package services

import (
	"fmt"
	"math"
	"time"
)

// CAD is display only (GYST-199, Jay's answer 285). Lines, reservations and
// refusals are all in USD; nothing here can allow or block an AI call.
//
// The rate is a dated constant in code, changed by PR, never fetched.
const (
	// USDCADRate is the Bank of Canada daily average rate: how many Canadian
	// dollars one US dollar bought on USDCADRateDate.
	USDCADRate     = 1.4247
	USDCADRateDate = "2026-11-27"
	USDCADSource   = "Bank of Canada daily average USD/CAD"
)

// FormatCAD converts micro-USD to a "C$1.23" string at the given rate and date.
// It returns ok false (the page then shows USD only and "CAD not shown") when
// the rate is missing, zero, negative, not a finite number, or when its date is
// not a past or current date in YYYY-MM-DD form.
func FormatCAD(micro int64, rate float64, rateDate string, now time.Time) (string, bool) {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return "", false
	}
	day, err := time.Parse("2006-01-02", rateDate)
	if err != nil {
		return "", false
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if day.After(today) {
		return "", false
	}
	// Whole cents, rounded half up, from integer micro-USD.
	cents := int64(math.Floor(float64(micro)*rate/10_000 + 0.5))
	return fmt.Sprintf("C$%d.%02d", cents/100, cents%100), true
}

// CADStaleDays is how old the rate may get before the page says so. The figure
// is still shown (CAD is display only and never blocks); only a notice is added.
const CADStaleDays = 90

// CADRateStale says whether the rate's date is more than CADStaleDays before
// now. A date that does not parse counts as stale.
func CADRateStale(rateDate string, now time.Time) bool {
	day, err := time.Parse("2006-01-02", rateDate)
	if err != nil {
		return true
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return today.Sub(day) > CADStaleDays*24*time.Hour
}

// FormatUSD renders micro-USD as "US$1.23", rounded half up to whole cents.
func FormatUSD(micro int64) string {
	cents := (micro + 5_000) / 10_000
	return fmt.Sprintf("US$%d.%02d", cents/100, cents%100)
}
