package db

import (
	"os"
	"path/filepath"
	"testing"
)

// GYST-202 R0: the run clock migration applies twice on a database that holds
// data, changes nothing that existed, starts the counter at 0 with no marks,
// and the trigger list is the contract (a drop in a later migration shows here).
func TestRunClockMigrationKeepsDataAndHasItsTriggers(t *testing.T) {
	const file = "20261226100000_run_clock.sql"
	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() < file {
			copyMigration(t, "../../migrations", dir, e.Name())
		}
	}
	database, err := Open(filepath.Join(t.TempDir(), "upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := Migrate(database, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO audit_events (at, actor_type, ingress, action, outcome) VALUES ('2026-01-01T00:00:00.000000000Z', 'human', 'public', 'login.failed', 'denied');
INSERT INTO health_coach_messages (role, text) VALUES ('user', 'made-up')`); err != nil {
		t.Fatal(err)
	}
	copyMigration(t, "../../migrations", dir, file)
	for i := 0; i < 2; i++ {
		if err := Migrate(database, dir); err != nil {
			t.Fatal(err)
		}
	}
	var audit, chat, clockRows, marks int
	var seconds int64
	if err := database.QueryRow(`SELECT (SELECT count(*) FROM audit_events), (SELECT count(*) FROM health_coach_messages), (SELECT count(*) FROM run_clock), (SELECT count(*) FROM run_marks), (SELECT seconds FROM run_clock)`).Scan(&audit, &chat, &clockRows, &marks, &seconds); err != nil {
		t.Fatal(err)
	}
	if audit != 1 || chat != 1 || clockRows != 1 || marks != 0 || seconds != 0 {
		t.Fatalf("audit %d chat %d run_clock rows %d marks %d seconds %d", audit, chat, clockRows, marks, seconds)
	}
	want := []string{"audit_rows_fixed", "audit_rows_id", "audit_rows_replace", "chat_id_fixed", "chat_id_positive",
		"run_clock_keep", "run_clock_one", "run_clock_step", "run_marks_audit", "run_marks_chat", "run_marks_insert", "run_marks_step"}
	rows, err := database.Query(`SELECT name FROM sqlite_master WHERE type='trigger' AND name IN ('` +
		"audit_rows_fixed','audit_rows_id','audit_rows_replace','chat_id_fixed','chat_id_positive','run_clock_keep','run_clock_one','run_clock_step','run_marks_audit','run_marks_chat','run_marks_insert','run_marks_step" + `') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		got = append(got, n)
	}
	if len(got) != len(want) {
		t.Fatalf("triggers %v, want %v (update only with a reviewed migration)", got, want)
	}
	assertNoForeignKeyViolations(t, database)
}
