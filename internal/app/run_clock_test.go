package app

import (
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-202 R0: the app ticks the counter at start (a baseline and the newest
// ids, before the first prune), and a start whose counter has no history deletes
// nothing whatever the dates say. B12: there is no tick at Close, because a stop
// in production never reaches Close; the time since the last tick is lost.
func TestAppTakesABaselineAtStartAndCountsNothingAtClose(t *testing.T) {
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
	var seconds int64
	if err := database.QueryRow(`SELECT nonce, seconds FROM run_clock`).Scan(&last, &seconds); err != nil {
		t.Fatal(err)
	}
	// Only a counting tick changes the nonce: the start tick is a baseline, and
	// Close adds no tick of its own.
	if last != "00000000000000000000000000000000" || seconds != 0 {
		t.Fatalf("run_clock after a start and a stop: nonce %s, seconds %d; want the untouched row", last, seconds)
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
