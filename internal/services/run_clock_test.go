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

func TestRunClockLoopTicksAtTheEndToo(t *testing.T) {
	svc, database := testServiceDB(t)
	svc.RunClock = svc.Repo.NewRunClock(nil)
	prev := runClockInterval
	runClockInterval = time.Hour // no interval tick can happen: only the last one
	t.Cleanup(func() { runClockInterval = prev })
	svc.RunClockAtStart(context.Background())
	before := runClockNonce(t, database)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.RunRunClockLoop(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not end")
	}
	if runClockNonce(t, database) == before {
		t.Fatal("no tick at shutdown: a restart more often than every 5 minutes would never count")
	}
}

func TestRunClockWithoutAClockIsHarmless(t *testing.T) {
	svc := testService(t)
	svc.RunClock = nil
	svc.RunClockAtStart(context.Background())
}
