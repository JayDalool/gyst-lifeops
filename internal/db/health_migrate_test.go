package db

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestHealthMigrationPreservesExistingData(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	// Migrations that extend the Health tables can only run once 018 exists,
	// so they join 018 in the second pass (#60).
	health := map[string]bool{"018_health_core.sql": true, "20261007010000_health_water.sql": true, "20261116100000_health_reference_targets.sql": true, "20261116120000_nutrition_diary.sql": true, "20261117100000_meal_item_ai_est_grams.sql": true, "20261123100000_meal_item_ai_est_macros.sql": true, "20261218100000_meal_item_ai_kept.sql": true}
	for _, entry := range entries {
		if !health[entry.Name()] {
			copyMigration(t, "../../migrations", dir, entry.Name())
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
	if _, err := database.Exec(`INSERT INTO tasks (title) VALUES ('Preserved task'); INSERT INTO projects (name) VALUES ('Preserved project'); INSERT INTO goals (title) VALUES ('Preserved goal')`); err != nil {
		t.Fatal(err)
	}
	// Compare all existing table rows and schema definitions, not just counts.
	var tables []string
	rows, err := database.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_migrations' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	capture := func() map[string]any {
		out := map[string]any{}
		for _, table := range tables {
			var schema string
			if err := database.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&schema); err != nil {
				t.Fatal(err)
			}
			out[table+" schema"] = schema
			// A WITHOUT ROWID table (GYST-243: nutrition_food_groups) has no rowid; its
			// primary key gives the same stable order.
			order := "rowid"
			if strings.Contains(schema, "WITHOUT ROWID") {
				if err := database.QueryRow(`SELECT group_concat('"' || name || '"', ', ') FROM (SELECT name FROM pragma_table_info(?) WHERE pk > 0 ORDER BY pk)`, table).Scan(&order); err != nil {
					t.Fatal(err)
				}
			}
			records, err := database.Query(`SELECT * FROM "` + table + `" ORDER BY ` + order)
			if err != nil {
				t.Fatal(err)
			}
			columns, err := records.Columns()
			if err != nil {
				t.Fatal(err)
			}
			values := [][]any{}
			for records.Next() {
				row := make([]any, len(columns))
				dest := make([]any, len(columns))
				for i := range row {
					dest[i] = &row[i]
				}
				if err := records.Scan(dest...); err != nil {
					t.Fatal(err)
				}
				values = append(values, row)
			}
			if err := records.Err(); err != nil {
				t.Fatal(err)
			}
			records.Close()
			out[table] = values
		}
		return out
	}
	before := capture()
	for name := range health {
		copyMigration(t, "../../migrations", dir, name)
	}
	for i := 0; i < 2; i++ {
		if err := Migrate(database, dir); err != nil {
			t.Fatal(err)
		}
	}
	if after := capture(); !reflect.DeepEqual(before, after) {
		t.Fatal("existing data or schema changed during Health migration")
	}
	for _, table := range []string{"health_cycles", "daily_health_snapshots", "health_weight_entries", "health_sync_states", "health_water_log", "health_reference_targets", "nutrition_foods", "nutrition_meals", "nutrition_meal_items"} {
		var count int
		if err := database.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("table %s missing or seeded: %d %v", table, count, err)
		}
	}
	assertNoForeignKeyViolations(t, database)
}
