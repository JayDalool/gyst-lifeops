package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-356: the backfill and the old-chat flip in
// 20261229100000_secretary_tainted_rows.sql, run for real on a throwaway database
// with fictional rows. Applied to a database that stood at the migration before it.

const taintedRowsMigration = "20261229100000_secretary_tainted_rows.sql"

func TestSecretaryTaintedRowsMigration(t *testing.T) {
	d := openAt(t, filepath.Join(t.TempDir(), "rows.db"))
	if err := Migrate(d, migrationsBefore(t, taintedRowsMigration, false)); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Exec(q, args...); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
	}
	const at = "2026-12-01T00:00:00.000000000Z"
	audit := func(action, target, outcome, detail string) {
		exec(`INSERT INTO audit_events (at, actor_type, ingress, action, target_ref, outcome, detail) VALUES (?, 'human', 'internal', ?, ?, ?, ?)`,
			at, action, target, outcome, detail)
	}
	n := 0
	approval := func(kind, target, status string, tainted int) {
		n++
		exec(`INSERT INTO approval_requests (agent, kind, origin, payload, payload_hash, idem_key, tainted, status, target_ref, created_at, expires_at)
			VALUES ('secretary', ?, 'chat', '{}', ?, ?, ?, ?, ?, ?, ?)`,
			kind, strings.Repeat("a", 64), strings.Repeat(string(rune('a'+n)), 64), tainted, status, target, at, at)
	}
	for i := 1; i <= 7; i++ {
		exec(`INSERT INTO tasks (id, title) VALUES (?, 'Fictional task')`, i)
		exec(`INSERT INTO projects (id, name) VALUES (?, 'Fictional project')`, i)
	}
	// Flagged: task 1 and project 2 by audit; task 3 and project 3 by an applied approval.
	audit("secretary.task.create", "task:1", "success", "tainted=1")
	audit("secretary.project.create", "project:2", "success", "tainted=1")
	approval("task.create", "task:3", "applied", 1)
	approval("project.create", "project:3", "applied", 1)
	// Not flagged: a clean card, a failed outcome, a pending or clean approval, the
	// other kind's id (task:N must not flag project N and the reverse), and an id that
	// only starts with the row's id (task:61 must not flag task 6).
	audit("secretary.task.create", "task:2", "success", "tainted=0")
	audit("secretary.task.create", "task:4", "failed", "tainted=1")
	audit("secretary.task.create", "task:61", "success", "tainted=1")
	audit("secretary.project.create", "project:5", "success", "tainted=0")
	audit("secretary.task.create", "task:7", "success", "tainted=1 ")
	approval("task.create", "task:5", "pending", 1)
	approval("task.create", "task:2", "applied", 0)
	approval("project.create", "project:4", "applied", 0)
	approval("task.create", "project:6", "applied", 1)
	approval("project.create", "task:6", "applied", 1)

	exec(`INSERT INTO assistant_turns (id, role, text, created_at) VALUES (1, 'user', 'A fictional question', ?)`, at)
	reply := func(id int, looked string, tainted any) {
		exec(`INSERT INTO assistant_turns (id, role, text, question_id, looked_at, tainted, created_at) VALUES (?, 'assistant', 'A fictional reply', 1, ?, ?, ?)`,
			id, looked, tainted, at)
	}
	reply(2, "list_tasks", 0)
	reply(3, "get_courses,list_projects", 0)
	reply(4, "list_mail", 0)
	reply(5, "", 0)
	reply(6, "list_tasks", nil)
	reply(7, "list_mail", 1)
	reply(8, "list_tasks,list_mail", 0)

	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	flagged := func(table string) string {
		rows, err := d.Query(`SELECT id FROM ` + table + ` WHERE secretary_tainted = 1 ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id int
			rows.Scan(&id)
			ids = append(ids, string(rune('0'+id)))
		}
		return strings.Join(ids, ",")
	}
	if got := flagged("tasks"); got != "1,3" {
		t.Errorf("flagged tasks = %q, want 1,3", got)
	}
	if got := flagged("projects"); got != "2,3" {
		t.Errorf("flagged projects = %q, want 2,3", got)
	}
	turns := map[int]string{}
	rows, err := d.Query(`SELECT id, COALESCE(CAST(tainted AS TEXT), 'NULL') FROM assistant_turns ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var v string
		rows.Scan(&id, &v)
		turns[id] = v
	}
	want := map[int]string{1: "NULL", 2: "1", 3: "1", 4: "0", 5: "0", 6: "NULL", 7: "1", 8: "1"}
	for id, w := range want {
		if turns[id] != w {
			t.Errorf("assistant_turns %d tainted = %s, want %s", id, turns[id], w)
		}
	}
}

// GYST-356: the rollback in the migration header, run for real.
func TestSecretaryTaintedRowsRollback(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("../../migrations", taintedRowsMigration))
	if err != nil {
		t.Fatal(err)
	}
	var drops []string
	for _, l := range strings.Split(string(body), "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(l, "--"))
		if strings.HasPrefix(l, "ALTER TABLE") && strings.Contains(l, "DROP COLUMN") {
			drops = append(drops, strings.TrimSuffix(l, ";"))
		}
	}
	if len(drops) != 2 {
		t.Fatalf("want 2 rollback statements in the header, found %v", drops)
	}
	d := openAt(t, filepath.Join(t.TempDir(), "rollback.db"))
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	hasCols := func() int {
		var c int
		d.QueryRow(`SELECT count(*) FROM pragma_table_info('tasks') WHERE name = 'secretary_tainted'`).Scan(&c)
		var p int
		d.QueryRow(`SELECT count(*) FROM pragma_table_info('projects') WHERE name = 'secretary_tainted'`).Scan(&p)
		return c + p
	}
	if hasCols() != 2 {
		t.Fatal("the columns are missing after the migration")
	}
	for _, s := range drops {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := d.Exec(`DELETE FROM schema_migrations WHERE filename = ?`, taintedRowsMigration); err != nil {
		t.Fatal(err)
	}
	if hasCols() != 0 {
		t.Fatal("a column remains after the rollback")
	}
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatalf("re-applying after the rollback: %v", err)
	}
	if hasCols() != 2 {
		t.Fatal("the columns are missing after re-applying")
	}
}
