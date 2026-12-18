package spendmeter

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
)

func amountReservation(amount int64) reservation {
	r := probeReservation()
	r.amount = amount
	return r
}

func monthOfRow(t *testing.T, database *sql.DB, id int64) string {
	t.Helper()
	var m string
	if err := database.QueryRow(`SELECT app_month FROM ai_spend_ledger WHERE id = ?`, id).Scan(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

// GYST-199 review (code p8 #2): one clock reading decides the month, the
// expiry cut-off, the breaker and created_at. A clock that jumps across
// midnight between two reads must not split the decision.
func TestReserveReadsTheClockOnce(t *testing.T) {
	database, _, _ := newFixture(t)
	var reads atomic.Int64
	// 23:59:59 local (UTC-5 here) on 31 December 2026, then every later read is in January.
	before := time.Date(2027, 1, 1, 4, 59, 59, 0, time.UTC)
	c := clock.Clock{Now: func() time.Time {
		if reads.Add(1) == 1 {
			return before
		}
		return before.Add(2 * time.Second)
	}}
	l := NewLedger(database, c)
	id, err := l.reserve(context.Background(), amountReservation(usd(1)))
	if err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 1 {
		t.Fatalf("reserve read the clock %d times, want once", reads.Load())
	}
	if m := monthOfRow(t, database, id); m != "2026-12" {
		t.Fatalf("row month %q, want the month of the one reading, 2026-12", m)
	}
}

func TestMonthIsFixedOnTheRow(t *testing.T) {
	ctx := context.Background()
	t.Run("a settlement after midnight stays in its month", func(t *testing.T) {
		database, l, fc := newFixture(t)
		fc.set(time.Date(2027, 1, 1, 4, 59, 0, 0, time.UTC)) // 23:59 on 31 Dec, Winnipeg
		id, err := l.reserve(ctx, amountReservation(usd(2)))
		if err != nil {
			t.Fatal(err)
		}
		fc.set(time.Date(2027, 1, 1, 5, 1, 0, 0, time.UTC)) // after midnight
		cost := usd(1)
		if err := l.settle(ctx, id, "settled", &cost, &tokenCount{in: 1, out: 1, served: "claude-sonnet-5"}); err != nil {
			t.Fatal(err)
		}
		if m := monthOfRow(t, database, id); m != "2026-12" {
			t.Fatalf("row month %q after a late settlement, want 2026-12", m)
		}
		if n, _ := l.Counted(ctx); n != 0 {
			t.Fatalf("January counted %d from a December row", n)
		}
	})
	t.Run("a zone change does not move a row", func(t *testing.T) {
		database, l, fc := newFixture(t)
		at := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC) // 23:00 on 30 Nov, Winnipeg
		fc.set(at)
		id, err := l.reserve(ctx, amountReservation(usd(3)))
		if err != nil {
			t.Fatal(err)
		}
		if m := monthOfRow(t, database, id); m != "2026-11" {
			t.Fatalf("row month %q, want 2026-11", m)
		}
		// The application zone becomes UTC: the same instant is now 1 December.
		utc := NewLedger(database, clock.Clock{Now: fc.Now, Loc: time.UTC})
		if n, _ := utc.Counted(ctx); n != 0 {
			t.Fatalf("after a zone change the November row counted %d in December", n)
		}
	})
	t.Run("a later month still counts after the clock goes back", func(t *testing.T) {
		database, l, fc := newFixture(t)
		seed(t, database, time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC), "settled", usd(4)) // year end: 2027-01
		fc.set(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
		if n, _ := l.Counted(ctx); n != usd(4) {
			t.Fatalf("a January row counted %d in December, want %d", n, usd(4))
		}
	})
	t.Run("the repeated daylight-saving hour keeps one month", func(t *testing.T) {
		toronto, err := clock.Load("America/Toronto")
		if err != nil {
			t.Fatal(err)
		}
		database, _, fc := newFixture(t)
		l := NewLedger(database, clock.Clock{Now: fc.Now, Loc: toronto})
		fc.set(time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)) // 01:30 EDT, the hour that repeats
		id, err := l.reserve(ctx, amountReservation(usd(1)))
		if err != nil {
			t.Fatal(err)
		}
		fc.set(time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)) // 01:30 EST
		id2, err := l.reserve(ctx, amountReservation(usd(1)))
		if err != nil {
			t.Fatal(err)
		}
		if monthOfRow(t, database, id) != "2026-11" || monthOfRow(t, database, id2) != "2026-11" {
			t.Fatal("rows on the repeated hour left November")
		}
	})
}

// The comparison is amount against room left, so a huge amount cannot
// overflow counted + amount into a pass.
func TestHugeAmountIsRefusedWithoutOverflow(t *testing.T) {
	database, l, _ := newFixture(t)
	seed(t, database, fixedNow.Add(-time.Hour), "settled", usd(10))
	for _, amount := range []int64{math.MaxInt64, math.MaxInt64 - usd(10) + 1, HardCapMicro} {
		if _, err := l.reserve(context.Background(), amountReservation(amount)); !errors.Is(err, ErrHardCap) {
			t.Errorf("amount %d: err = %v, want ErrHardCap", amount, err)
		}
	}
	// Exact cap equality passes: 10 USD counted, 20 USD more is exactly 30.
	r := amountReservation(usd(20))
	r.class = ClassUrgent
	if _, err := l.reserve(context.Background(), r); err != nil {
		t.Fatalf("exactly 30.00 USD: %v", err)
	}
	_ = database
}

// GYST-199 review (security p5 #4): 19.95 settled and a stale 0.05 hold. A
// refused request must keep the expiry it did, Settings must list the hold,
// and Jay must be able to correct it without a restart.
func TestStaleHoldIsVisibleAndCorrectableAfterARefusal(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	seed(t, database, fixedNow.Add(-2*time.Hour), "settled", usd(19.95))
	seed(t, database, fixedNow.Add(-11*time.Minute), "reserved", usd(0.05)) // id 2, stale
	fc.set(fixedNow)
	if _, err := l.reserve(ctx, amountReservation(usd(0.10))); !errors.Is(err, ErrOperatingLimit) {
		t.Fatalf("request over 20.00: err = %v, want ErrOperatingLimit", err)
	}
	var state string
	database.QueryRow(`SELECT state FROM ai_spend_ledger WHERE id = 2`).Scan(&state)
	if state != "expired" {
		t.Fatalf("stale row is %q after a refusal, want expired (kept)", state)
	}
	snap, err := l.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Held) != 1 || snap.Held[0].ID != 2 || snap.InFlight != 0 {
		t.Fatalf("Settings sees held %+v in flight %d, want the stale row held and nothing in flight", snap.Held, snap.InFlight)
	}
	if err := l.Correct(ctx, 2, 0, ReasonNotBilled, testWho); err != nil {
		t.Fatalf("correct the stale hold: %v", err)
	}
	if _, err := l.reserve(ctx, amountReservation(usd(0.04))); err != nil {
		t.Fatalf("after the correction: %v", err)
	}
}

// A stale reservation nobody has expired yet (no request since) is listed and
// correctable straight from Settings.
func TestStaleReservationNobodyExpiredIsListedAndCorrectable(t *testing.T) {
	database, l, _ := newFixture(t)
	ctx := context.Background()
	seed(t, database, fixedNow.Add(-30*time.Minute), "reserved", usd(0.05))
	snap, err := l.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Held) != 1 || snap.InFlight != 0 {
		t.Fatalf("held %+v in flight %d, want the stale hold listed", snap.Held, snap.InFlight)
	}
	if err := l.Correct(ctx, snap.Held[0].ID, usd(0.01), ReasonBilledLess, testWho); err != nil {
		t.Fatal(err)
	}
	if n, _ := l.Counted(ctx); n != usd(0.01) {
		t.Fatalf("counted %d after the correction, want %d", n, usd(0.01))
	}
}

// A prior-month row that still drives a pause stays listed so it can be corrected.
func TestPriorMonthRowDrivingAPauseIsListed(t *testing.T) {
	database, l, fc := newFixture(t)
	for i := 0; i < 3; i++ {
		seed(t, database, time.Date(2026, 12, 1, 4, 50, 0, 0, time.UTC), "unclear", 1) // 23:50 on 30 Nov
	}
	fc.set(time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC)) // 00:00 on 1 Dec, inside the pause
	snap, err := l.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Paused || len(snap.Held) != 3 {
		t.Fatalf("paused %v held %d, want paused with the 3 November rows listed", snap.Paused, len(snap.Held))
	}
}

// GYST-199 review (code p8 #7, security p5 #5): future-dated rows must not
// anchor the pause in the future.
func TestFutureDatedRowsAnchorThePauseAtStartup(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		seed(t, database, fixedNow.Add(48*time.Hour), "reserved", 1)
	}
	if err := l.ExpireStale(ctx); err != nil {
		t.Fatal(err)
	}
	fc.set(fixedNow.Add(14 * time.Minute))
	if _, err := l.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("14 minutes after startup: err = %v, want ErrPaused", err)
	}
	fc.set(fixedNow.Add(15*time.Minute + time.Second))
	if _, err := l.reserve(ctx, probeReservation()); err != nil {
		t.Fatalf("one probe 15 minutes after startup: %v", err)
	}
	if _, err := l.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("a second probe: err = %v, want ErrPaused", err)
	}
}

// Skipped rows (released, corrected) are not read as the newest 200, so many
// of them cannot hide an unresolved run, and a released probe cannot erase it.
func TestManySkippedRowsDoNotHideAnUnresolvedRun(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		seedUnclear(t, database, fixedNow)
	}
	fc.set(fixedNow.Add(16 * time.Minute))
	id, err := l.reserve(ctx, probeReservation()) // the probe
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if err := l.settle(ctx, id, "released", &zero, nil); err != nil { // nothing was sent
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		seed(t, database, fixedNow.Add(16*time.Minute), "released", 0)
	}
	// Inside a fresh pause window the run is still 3: a released probe did not end it.
	fc.set(fixedNow.Add(5 * time.Minute))
	if _, err := l.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("250 released rows after 3 unclear: err = %v, want ErrPaused", err)
	}
}

func TestClockSetBackDoesNotAnchorThePauseInTheFuture(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		seedUnclear(t, database, fixedNow)
	}
	back := fixedNow.Add(-24 * time.Hour)
	fc.set(back)
	if _, err := l.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("clock set back: err = %v, want ErrPaused", err)
	}
	// The origin is stored once, so a restart agrees and the pause ends 15 minutes on.
	restarted := NewLedger(database, clock.Clock{Now: fc.Now})
	fc.set(back.Add(14 * time.Minute))
	if _, err := restarted.reserve(ctx, probeReservation()); !errors.Is(err, ErrPaused) {
		t.Fatalf("after restart, 14 minutes: err = %v, want ErrPaused", err)
	}
	fc.set(back.Add(16 * time.Minute))
	if _, err := restarted.reserve(ctx, probeReservation()); err != nil {
		t.Fatalf("after restart, 16 minutes: probe err = %v", err)
	}
	var stored int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE effective_at IS NOT NULL`).Scan(&stored)
	if stored != 3 {
		t.Fatalf("%d rows carry an effective origin, want 3", stored)
	}
}

// Racing probes: ten callers after a pause; exactly one gets through.
func TestRacingProbesLetExactlyOneThrough(t *testing.T) {
	database, l, fc := newFixture(t)
	for i := 0; i < 3; i++ {
		seedUnclear(t, database, fixedNow)
	}
	fc.set(fixedNow.Add(16 * time.Minute))
	var wg sync.WaitGroup
	var ok atomic.Int64
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := l.reserve(context.Background(), probeReservation()); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d probes went through, want 1", ok.Load())
	}
}
