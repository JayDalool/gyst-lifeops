package services

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// GYST-202 R0. These use the real counter hook (pruneSeen nil), unlike the
// shared test service that hands in "seen long ago".

func runClockNonce(t *testing.T, database *sql.DB) string {
	t.Helper()
	var n string
	if err := database.QueryRow(`SELECT nonce FROM run_clock`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPruneWithNoUsableCounterDeletesNothingAndReportsIt(t *testing.T) {
	svc, database := testServiceDB(t)
	svc.pruneSeen = nil
	svc.Now = func() time.Time { return prunePinned }
	seedAuditAt(t, svc, prunePinned.Add(-3*securityRetention), AuditActionLoginFailed, "ancient")
	seedAuditAt(t, svc, prunePinned.Add(-2*securityRetention), AuditActionLoginFailed, "older")
	seedAuditAt(t, svc, prunePinned, AuditActionLoginFailed, "newest")
	// The counter row lost (production can't delete it; the test drops the trigger).
	if _, err := database.Exec(`DROP TRIGGER run_clock_keep`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`DELETE FROM run_clock`); err != nil {
		t.Fatal(err)
	}
	sec, life, err := svc.PruneAuditEvents(context.Background())
	if err == nil || sec != 0 || life != 0 {
		t.Fatalf("prune without a counter: %d/%d deleted, err %v", sec, life, err)
	}
	if got := len(remainingRefs(t, svc)); got != 3 {
		t.Fatalf("%d rows left, want all 3", got)
	}
}

func TestPruneWithAFreshCounterDeletesNothingEvenWithOldDates(t *testing.T) {
	svc, _ := testServiceDB(t)
	svc.pruneSeen = nil
	svc.Now = func() time.Time { return prunePinned }
	svc.RunClock = svc.Repo.NewRunClock(nil)
	seedAuditAt(t, svc, prunePinned.Add(-3*securityRetention), AuditActionLoginFailed, "ancient")
	seedAuditAt(t, svc, prunePinned, AuditActionLoginFailed, "newest")
	svc.RunClockAtStart(context.Background())
	sec, life, err := svc.PruneAuditEvents(context.Background())
	if err != nil || sec != 0 || life != 0 {
		t.Fatalf("a counter of 0 seconds deleted %d/%d (err %v): dates alone must not delete", sec, life, err)
	}
}

// GYST-202 B12: the loop ticks on its interval and stops when ctx ends, with no
// last tick (the server never reaches App.Close on a stop, so a claim of one
// would be untrue). The loss per restart is at most one interval.
func TestRunClockLoopTicksOnItsIntervalAndNotAtTheEnd(t *testing.T) {
	svc, database := testServiceDB(t)
	svc.RunClock = svc.Repo.NewRunClock(nil)
	prev := runClockInterval
	runClockInterval = 20 * time.Millisecond
	t.Cleanup(func() { runClockInterval = prev })
	svc.RunClockAtStart(context.Background())
	before := runClockNonce(t, database)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.RunRunClockLoop(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for runClockNonce(t, database) == before {
		if time.Now().After(deadline) {
			t.Fatal("no interval tick within 10 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	runClockInterval = time.Hour // read by a new loop only; this one keeps its ticker
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not end")
	}
	last := runClockNonce(t, database)
	time.Sleep(50 * time.Millisecond)
	if runClockNonce(t, database) != last {
		t.Fatal("the counter was written after the loop ended")
	}
}

func TestRunClockWithoutAClockIsHarmless(t *testing.T) {
	svc := testService(t)
	svc.RunClock = nil
	svc.RunClockAtStart(context.Background())
}
