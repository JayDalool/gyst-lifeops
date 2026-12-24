package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-181 c5/c2: the migration only adds a nullable column; old rows keep every
// value and get no weight. Fictional rows.
func TestHealthFoodServingGramsMigration(t *testing.T) {
	const newest = "20261226100000_health_food_serving_grams.sql"
	src := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "migrations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != newest {
			copyMigration(t, src, dir, e.Name())
		}
	}
	database, err := Open(filepath.Join(t.TempDir(), "hf.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := Migrate(database, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO health_foods (name, serving, kcal, active) VALUES
		('Old A', '1 scoop (30 g)', 120, 1), ('Old B', '', NULL, 0), ('Old C', '2 slices', 0, 1)`); err != nil {
		t.Fatal(err)
	}
	copyMigration(t, src, dir, newest)
	if err := Migrate(database, dir); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(database, dir); err != nil { // a second run is a no-op
		t.Fatal(err)
	}
	var n, withWeight int
	if err := database.QueryRow(`SELECT COUNT(*), COUNT(serving_grams) FROM health_foods`).Scan(&n, &withWeight); err != nil || n != 3 || withWeight != 0 {
		t.Fatalf("rows %d with weight %d (%v): nothing may be filled from the serving text", n, withWeight, err)
	}
	var kcal float64
	var serving string
	if err := database.QueryRow(`SELECT serving, kcal FROM health_foods WHERE name = 'Old A'`).Scan(&serving, &kcal); err != nil || serving != "1 scoop (30 g)" || kcal != 120 {
		t.Fatalf("old values changed: %q %v %v", serving, kcal, err)
	}
	for _, bad := range []string{"0", "0.5", "5001", "-1", "'thirty'", "'30 g'", "''", "x'00'"} {
		if _, err := database.Exec(`INSERT INTO health_foods (name, serving_grams) VALUES ('Bad', ` + bad + `)`); err == nil {
			t.Errorf("serving_grams %s was accepted", bad)
		}
	}
	for _, ok := range []string{"NULL", "1", "5000", "30", "'30'", "30.5"} {
		if _, err := database.Exec(`INSERT INTO health_foods (name, serving_grams) VALUES ('Good', ` + ok + `)`); err != nil {
			t.Errorf("serving_grams %s refused: %v", ok, err)
		}
	}
	var typ string
	if err := database.QueryRow(`SELECT typeof(serving_grams) FROM health_foods WHERE name = 'Good' AND serving_grams = 30 LIMIT 1`).Scan(&typ); err != nil || typ != "real" {
		t.Fatalf("30 reads back as %q (%v)", typ, err)
	}
	for _, check := range []string{"integrity_check", "foreign_key_check"} {
		var out string
		if err := database.QueryRow(`PRAGMA ` + check).Scan(&out); err != nil && !strings.Contains(err.Error(), "no rows") {
			t.Fatal(err)
		} else if check == "integrity_check" && out != "ok" {
			t.Fatalf("integrity: %s", out)
		}
	}
}
