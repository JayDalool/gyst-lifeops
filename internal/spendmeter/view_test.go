package spendmeter

import (
	"context"
	"testing"
	"time"
)

func TestSnapshotReadsHeldRowsReadingAndEstimate(t *testing.T) {
	database, l, fc := newFixture(t)
	ctx := context.Background()
	snap, err := l.Snapshot(ctx)
	if err != nil || snap.CountedMicro != 0 || snap.HasReading || len(snap.Held) != 0 || snap.Paused || snap.InFlight != 0 {
		t.Fatalf("empty ledger: %+v %v", snap, err)
	}
	seed(t, database, fc.Now().Add(-3*time.Hour), "settled", usd(1))
	seed(t, database, fc.Now().Add(-2*time.Hour), "unclear", usd(2))
	seed(t, database, fc.Now().Add(-time.Hour), "expired", usd(3))
	seed(t, database, fc.Now().Add(-time.Minute), "reserved", usd(0.5))
	snap, err = l.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.CountedMicro != usd(6.5) || snap.InFlight != 1 || !snap.HasReading || snap.LastMicro != usd(1) || snap.LastAt != "2026-12-13" {
		t.Fatalf("snapshot: %+v", snap)
	}
	if len(snap.Held) != 2 || snap.Held[0].HeldMicro != usd(3) || snap.Held[1].HeldMicro != usd(2) {
		t.Fatalf("held: %+v", snap.Held)
	}
	if snap.AboveEstimate {
		t.Error("above-estimate set with no such row")
	}
	// A correction removes the row from the held list and lowers counted spend.
	if err := l.Correct(ctx, snap.Held[0].ID, usd(0.25), ReasonBilledLess, testWho); err != nil {
		t.Fatal(err)
	}
	snap, _ = l.Snapshot(ctx)
	if len(snap.Held) != 1 || snap.CountedMicro != usd(3.75) {
		t.Fatalf("after correction: %+v", snap)
	}
	if done, _ := l.Corrected(ctx, snap.Held[0].ID); done {
		t.Error("an uncorrected row reads as corrected")
	}
}

func TestSnapshotErrorsWhenTheLedgerIsUnreadable(t *testing.T) {
	database, l, _ := newFixture(t)
	if _, err := database.Exec(`DROP TABLE ai_spend_corrections`); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Snapshot(context.Background()); err == nil {
		t.Fatal("no error from an unreadable ledger")
	}
}

func TestHasPriceAndIsOpus(t *testing.T) {
	if !HasPrice("anthropic", "claude-sonnet-5-5") || HasPrice("anthropic", "gpt-6.1-sol") || HasPrice("openai", "claude-sonnet-5-5") || HasPrice("anthropic", "gpt-5.6-sol") || HasPrice("anthropic", "") {
		t.Error("HasPrice disagrees with the price table")
	}
	if !IsOpus("claude-opus-5-5") || IsOpus("claude-sonnet-5-5") {
		t.Error("IsOpus is wrong")
	}
}
