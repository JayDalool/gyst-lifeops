package repository

import (
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
)

// GYST-337: the per-reply taint flag is stored as 0 or 1, and a row with no flag
// (written before the column existed) reads as tainted.
func TestAssistantReplyTaintFlag(t *testing.T) {
	repo := testRepository(t)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, tainted := range []bool{false, true} {
		q, err := repo.AddAssistantQuestion("A fictional question", at)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.AddAssistantReply(q, "A fictional reply", "answer", nil, 0, tainted, at); err != nil {
			t.Fatal(err)
		}
	}
	q, err := repo.AddAssistantQuestion("An old question", at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.Exec(`INSERT INTO assistant_turns (role, text, question_id, kind, looked_at, left_out, created_at)
		VALUES ('assistant', 'An old reply', ?, 'answer', '', 0, ?)`, q, clock.FormatInstant(at)); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.ListAssistantTurns(20)
	if err != nil {
		t.Fatal(err)
	}
	var got []bool
	for _, r := range rows {
		if r.Role == "assistant" {
			got = append(got, r.Tainted)
		}
	}
	want := []bool{false, true, true}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("tainted flags = %v, want %v", got, want)
	}
}
