package repository

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// GYST-202 B11/B12: a lost run_marks table stops every audit insert and every
// Coach message (their triggers read it). The repair step is the file Jay runs,
// docs/runbooks/run-marks-repair.sql; this test runs that same file on a
// damaged database, then checks that writing works again, that the table is the
// migration's own, and that the empty marks delete nothing early.
func TestRunMarksRepairStep(t *testing.T) {
	script, err := os.ReadFile("../../docs/runbooks/run-marks-repair.sql")
	if err != nil {
		t.Fatal(err)
	}
	r, m, k := newClockRepo(t)
	addAudit(t, r, atDay(0))
	tick(t, k, m, 0)
	warp(t, r, k, 30)

	// What the migration made, to compare with what the repair makes.
	schema := func() map[string]string {
		rows, err := r.db.Query(`SELECT name, sql FROM sqlite_master WHERE tbl_name = 'run_marks' ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var name, sql string
			if err := rows.Scan(&name, &sql); err != nil {
				t.Fatal(err)
			}
			out[name] = strings.Join(strings.Fields(sql), " ")
		}
		return out
	}
	before := schema()
	if len(before) != 5 { // table, two indexes, two triggers
		t.Fatalf("run_marks objects from the migration: %v", before)
	}

	// The damage: the table is gone. Audit and chat writes fail, and so does a tick.
	if _, err := r.db.Exec(`DROP TABLE run_marks`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	row := AuditEvent{At: atDay(31), ActorType: "human", ActorRef: "x", Ingress: "public", Action: "login.failed", Outcome: "denied"}
	if err := r.InsertAuditEvent(ctx, row); err == nil {
		t.Fatal("an audit row was stored with run_marks gone: the damage case is not the one the repair is for")
	}
	if _, err := r.db.Exec(`INSERT INTO health_coach_messages (role, text, created_at) VALUES ('user', 'made-up', ?)`, atDay(31)); err == nil {
		t.Fatal("a chat message was stored with run_marks gone")
	}
	m.at += 5 * time.Minute
	if err := k.Tick(ctx); err == nil {
		t.Fatal("a tick worked with run_marks gone")
	}

	// The repair, as Jay runs it: the whole file on one connection.
	conn, err := r.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, string(script)); err != nil {
		t.Fatalf("repair file: %v", err)
	}
	conn.Close()
	after := schema()
	for name, sql := range before {
		if after[name] != sql {
			t.Errorf("%s after the repair:\n%s\nwant the migration's:\n%s", name, after[name], sql)
		}
	}
	if len(after) != len(before) {
		t.Errorf("run_marks objects after the repair: %v", after)
	}

	// Writing works again, and a second run of the file changes nothing.
	if err := r.InsertAuditEvent(ctx, row); err != nil {
		t.Fatalf("audit insert after the repair: %v", err)
	}
	if _, err := r.db.Exec(`INSERT INTO health_coach_messages (role, text, created_at) VALUES ('user', 'made-up', ?)`, atDay(31)); err != nil {
		t.Fatalf("chat insert after the repair: %v", err)
	}
	if _, err := r.db.Exec(string(script)); err != nil {
		t.Fatalf("second run of the repair file: %v", err)
	}
	tick(t, k, m, 0) // a baseline again (the failed tick dropped it); marks today's ids
	var marks int
	if err := r.db.QueryRow(`SELECT count(*) FROM run_marks WHERE type = 'audit' AND max_id = 2`).Scan(&marks); err != nil || marks != 1 {
		t.Fatalf("no new audit mark after the repair: %d %v", marks, err)
	}

	// Empty marks are late, never early: the row from day 0 is 30 counted days
	// old, but its new mark is from today, so a wall clock far ahead deletes nothing.
	warp(t, r, k, 357)
	if n, err := r.PruneAuditBatches(ctx, atDay(3650), nil, false, 365*24*time.Hour, nil); err != nil || n != 0 {
		t.Fatalf("prune 357 counted days after the repair: deleted %d, err %v; want 0", n, err)
	}
	warp(t, r, k, 1)
	if n, err := r.PruneAuditBatches(ctx, atDay(3650), nil, false, 365*24*time.Hour, nil); err != nil || n != 2 {
		t.Fatalf("prune 358 counted days after the repair: deleted %d, err %v; want both rows", n, err)
	}
}

// The repair file names the migration it copies; a renamed migration must take
// the file with it.
func TestRunMarksRepairFileNamesTheMigration(t *testing.T) {
	script, err := os.ReadFile("../../docs/runbooks/run-marks-repair.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"20261231100000_run_clock.sql"} {
		if !strings.Contains(string(script), name) {
			t.Fatalf("repair file does not name %s", name)
		}
		if _, err := os.Stat(filepath.Join("../../migrations", name)); err != nil {
			t.Fatalf("migration named by the repair file: %v", err)
		}
	}
}
