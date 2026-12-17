package secretary_test

import (
	"testing"
	"time"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// GYST-256: Skipped is this Catalogue's own count of what it left out, so a turn
// can say "some items were left out" without the package-wide day total.
func TestSkippedPerTurn(t *testing.T) {
	e := secretarytest.New(t)
	e.SeedTasks()
	task := models.Task{Title: "Pay with 4111 1111 1111 1111", Category: "personal", Priority: "high", Status: "pending", DueDate: "2026-11-19", RepeatType: "none"}
	if err := e.Svc.Repo.CreateTask(&task); err != nil {
		t.Fatal(err)
	}
	mk := func() *secretary.Catalogue {
		c, err := secretary.New(secretary.Deps{Service: e.Svc, Health: secretarytest.FakeHealth{}, Budget: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Wait)
		return c
	}
	a, b := mk(), mk()
	if a.Skipped() != 0 || b.Skipped() != 0 {
		t.Fatal("a new Catalogue starts at 0")
	}
	if _, err := secretarytest.Run(t, a, "list_tasks", `{}`); err != nil {
		t.Fatal(err)
	}
	if a.Skipped() != 1 || b.Skipped() != 0 {
		t.Fatalf("counts a=%d b=%d, want 1 and 0", a.Skipped(), b.Skipped())
	}
	// The brief's own prune of the same row is counted by the Catalogue that built it.
	day, err := secretary.ResolveDate("", e.Svc.Clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.BuildDayBrief(day); err != nil {
		t.Fatal(err)
	}
	if b.Skipped() < 1 {
		t.Fatalf("a brief that left a row out must count it, got %d", b.Skipped())
	}
	// CheckRequest drops a past message: that is not this turn's data and no
	// Catalogue counts it.
	before := a.Skipped()
	if _, err := secretary.CheckRequest("rules", nil, []healthcoach.Message{{Role: "user", Text: "4111 1111 1111 1111"}, {Role: "assistant", Text: "ok"}, {Role: "user", Text: "q"}}); err != nil {
		t.Fatal(err)
	}
	if a.Skipped() != before {
		t.Fatal("a dropped past message was counted")
	}
}
