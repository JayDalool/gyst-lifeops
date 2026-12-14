package repository

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-213: scripts/ops/gyst213-bad-dates.sql counts bad stored dates per
// column and prints only column names and numbers.
func TestBadDatesSQLCountsPerColumn(t *testing.T) {
	r := testRepository(t)
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ops", "gyst213-bad-dates.sql"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := r.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// projects: NULL, valid, empty (not bad), and bad values per column.
	mustExec(`INSERT INTO projects (name, start_date, target_date) VALUES ('a', NULL, NULL)`)
	mustExec(`INSERT INTO projects (name, start_date, target_date) VALUES ('b', '2026-01-15', '2026-12-31')`)
	mustExec(`INSERT INTO projects (name, start_date, target_date) VALUES ('c', '', '')`)
	mustExec(`INSERT INTO projects (name, start_date, target_date) VALUES ('d', '2026-02-30', '2026-01-15')`)
	mustExec(`INSERT INTO projects (name, start_date, target_date) VALUES ('e', '2026-2-3', ' 2026-01-15')`)
	mustExec(`INSERT INTO projects (name, start_date, target_date) VALUES ('f', '0000-01-01', 'x')`)
	var pid int64
	if err := r.db.QueryRow(`SELECT id FROM projects WHERE name = 'b'`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	for _, d := range []any{nil, "2026-01-15", "", "2026-13-01", "2026-01-15T10:00"} {
		mustExec(`INSERT INTO project_items (project_id, title, due_date) VALUES (?, 'i', ?)`, pid, d)
	}
	for _, d := range []string{"2026-07-13", "", "2026-07-1", "x"} {
		mustExec(`INSERT INTO roadmap_weekly_reviews (week_start) VALUES (?)`, d)
	}
	mustExec(`INSERT INTO courses (name, target_date) VALUES ('c1', NULL)`)
	mustExec(`INSERT INTO courses (name, target_date) VALUES ('c2', '2026-05-05')`)
	mustExec(`INSERT INTO courses (name, target_date) VALUES ('c3', '2026-05-35')`)
	var cid int64
	if err := r.db.QueryRow(`SELECT id FROM courses WHERE name = 'c2'`).Scan(&cid); err != nil {
		t.Fatal(err)
	}
	for _, d := range []any{nil, "2026-05-05", "9999-12-32", "  "} {
		mustExec(`INSERT INTO learning_blocks (course_id, title, due_date) VALUES (?, 'b', ?)`, cid, d)
	}
	for _, d := range []any{nil, "2026-05-05", "bad"} {
		mustExec(`INSERT INTO roadmap_milestones (project_id, title, due_date) VALUES (?, 'm', ?)`, pid, d)
	}

	want := map[string]int{
		"projects.start_date":               3,
		"projects.target_date":              2,
		"project_items.due_date":            2,
		"roadmap_weekly_reviews.week_start": 3,
		"courses.target_date":               1,
		"learning_blocks.due_date":          2,
		"roadmap_milestones.due_date":       1,
	}
	got := map[string]int{}
	for _, stmt := range strings.Split(string(script), ";") {
		// Drop comment lines, then run what is left as one SELECT.
		var lines []string
		for _, line := range strings.Split(stmt, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "--") {
				lines = append(lines, line)
			}
		}
		q := strings.TrimSpace(strings.Join(lines, "\n"))
		if q == "" {
			continue
		}
		if !strings.HasPrefix(strings.ToUpper(q), "SELECT") {
			t.Fatalf("script has a non-SELECT statement: %.40s", q)
		}
		rows, err := r.db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		if len(cols) != 2 {
			t.Fatalf("columns = %v; want name and count only", cols)
		}
		for rows.Next() {
			var name string
			var n sql.NullInt64
			if err := rows.Scan(&name, &n); err != nil {
				t.Fatal(err)
			}
			got[name] = int(n.Int64)
		}
		rows.Close()
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %d; want %d", k, got[k], v)
		}
	}
}
