package app

import (
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-202 R0: the app ticks the counter at start (marks the newest ids before
// the first prune), once more as it stops, and a start whose counter has no history deletes nothing
// whatever the dates say.
func TestAppTicksTheRunClockAtStartAndAtClose(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "clock.db"), "")
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var last string
	if err := database.QueryRow(`SELECT nonce FROM run_clock`).Scan(&last); err != nil {
		t.Fatal(err)
	}
	// The start tick only takes a baseline; only a tick that counts changes the nonce.
	if last == "00000000000000000000000000000000" {
		t.Fatal("no counting tick at Close")
	}
}

func TestAppStartWithAnEmptyCounterDeletesNoAuditRow(t *testing.T) {
	cfg := timezoneConfig(t, filepath.Join(t.TempDir(), "prune.db"), "")
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(`INSERT INTO audit_events (at, actor_type, ingress, action, outcome) VALUES ('2001-01-01T00:00:00.000000000Z', 'human', 'public', 'login.failed', 'denied'),
('2099-01-01T00:00:00.000000000Z', 'human', 'public', 'login.failed', 'denied')`); err != nil {
		t.Fatal(err)
	}
	a.Close()
	b, err := New(cfg) // a new start prunes: the 2001 row is old by date, not by the counter
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var marks int
	if err := b.DB.QueryRow(`SELECT count(*) FROM run_marks WHERE type = 'audit' AND max_id = 2`).Scan(&marks); err != nil || marks != 1 {
		t.Fatalf("no id mark for the audit rows after start: %d %v", marks, err)
	}
	var n int
	if err := b.DB.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&n); err != nil || n < 2 {
		t.Fatalf("%d audit rows after a start, want both kept (err %v)", n, err)
	}
}
