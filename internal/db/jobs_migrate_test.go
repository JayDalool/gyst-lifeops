package db

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// GYST-200 J1 two-pass test: a database that already holds data gets the jobs
// migration, twice. Nothing that existed may change, the job tables must be
// empty (job_state: its one row), and every table must still answer a rowid
// query (master's TestHealthMigrationPreservesExistingData reads one from every
// table, which is why the draft's WITHOUT ROWID table was dropped).
func TestJobsMigrationKeepsExistingData(t *testing.T) {
	const jobsFile = "20261221100000_jobs.sql"
	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() < jobsFile { // jobs and anything later wait for the second pass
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
	if _, err := database.Exec(`INSERT INTO tasks (title) VALUES ('Preserved task'); INSERT INTO projects (name) VALUES ('Preserved project')`); err != nil {
		t.Fatal(err)
	}
	capture := func() map[string]any {
		out := map[string]any{}
		rows, err := database.Query(`SELECT name, sql FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations' ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		type tbl struct{ name, schema string }
		var tables []tbl
		for rows.Next() {
			var x tbl
			if err := rows.Scan(&x.name, &x.schema); err != nil {
				t.Fatal(err)
			}
			tables = append(tables, x)
		}
		rows.Close()
		for _, x := range tables {
			if strings.HasPrefix(x.name, "job") {
				continue
			}
			out[x.name+" schema"] = x.schema
			order := "rowid"
			if strings.Contains(x.schema, "WITHOUT ROWID") {
				database.QueryRow(`SELECT group_concat('"' || name || '"', ', ') FROM (SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk)`, x.name).Scan(&order)
			}
			r, err := database.Query(`SELECT * FROM "` + x.name + `" ORDER BY ` + order)
			if err != nil {
				t.Fatalf("table %s: %v", x.name, err)
			}
			cols, _ := r.Columns()
			var values [][]any
			for r.Next() {
				row, dest := make([]any, len(cols)), make([]any, len(cols))
				for i := range row {
					dest[i] = &row[i]
				}
				if err := r.Scan(dest...); err != nil {
					t.Fatal(err)
				}
				values = append(values, row)
			}
			r.Close()
			out[x.name] = values
		}
		return out
	}
	before := capture()
	copyMigration(t, "../../migrations", dir, jobsFile)
	for i := 0; i < 2; i++ {
		if err := Migrate(database, dir); err != nil {
			t.Fatal(err)
		}
	}
	if after := capture(); !reflect.DeepEqual(before, after) {
		t.Fatal("existing data or schema changed during the jobs migration")
	}
	for _, table := range []string{"jobs", "job_effects", "job_webhook_events"} {
		var n int
		if err := database.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("table %s missing or seeded: %d %v", table, n, err)
		}
	}
	var seq int64
	var states int
	if err := database.QueryRow(`SELECT effect_seq, (SELECT count(*) FROM job_state) FROM job_state`).Scan(&seq, &states); err != nil || seq != 0 || states != 1 {
		t.Fatalf("job_state: seq %d rows %d %v", seq, states, err)
	}
	// The trigger list is part of the contract: a drop in a later migration shows here.
	var triggers int
	database.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'job%'`).Scan(&triggers)
	if triggers != 21 {
		t.Fatalf("job triggers = %d, want 21 (update the number only with a reviewed migration)", triggers)
	}
	assertNoForeignKeyViolations(t, database)
}
