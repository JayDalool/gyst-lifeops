package db

import (
	"path/filepath"
	"testing"
)

// GYST-181 c5: the rollback rehearsal on a throwaway database with fictional
// rows. The "base build" is played by the SQL it ran before this change: its
// explicit column lists never name serving_grams. The checks: the base build can
// list, edit and log a weighted food and the weight survives its edit; a Backup
// verifies and restores with the weight intact; a second Migrate is a no-op.
func TestHealthFoodServingGramsRollbackRehearsal(t *testing.T) {
	dir := t.TempDir()
	database, err := Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := database.Exec(q, args...); err != nil {
			t.Fatalf("%v: %s", err, q)
		}
	}
	// New build: a weighted food and its mirror version.
	exec(`INSERT INTO health_foods (name, serving, kcal, protein_g, active, serving_grams) VALUES ('Test powder', '1 scoop', 100, 20, 1, 40)`)
	exec(`INSERT INTO nutrition_foods (provider, provider_id, version, name, normalized_name, basis, serving_label, serving_grams, kcal, data_provenance, dataset_version, created_at)
 VALUES ('user', 'health_food:1', 1, 'Test powder', 'test powder', 'per_serving', '1 scoop', 40, 100, 'user', '', ?)`, nutInstant)

	// Base build: its list, its edit (old column list) and a logged meal.
	var name string
	if err := database.QueryRow(`SELECT id, name, serving, kcal, protein_g, carbs_g, fat_g, fiber_g, notes, active FROM health_foods WHERE id = 1`).Scan(new(int64), &name, new(string), new(float64), new(float64), new(any), new(any), new(any), new(string), new(bool)); err != nil {
		t.Fatalf("the base build cannot list the food: %v", err)
	}
	exec(`UPDATE health_foods SET name = 'Test powder v2', serving = '1 scoop', kcal = 110, protein_g = 20, carbs_g = NULL, fat_g = NULL, fiber_g = NULL, notes = '', active = 1, updated_at = CURRENT_TIMESTAMP WHERE id = 1`)
	exec(`INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at) VALUES ('2026-12-26', 'lunch', 'manual', ?, ?)`, "d0000000000000000000000000000000", nutInstant)
	exec(`INSERT INTO nutrition_meal_items (meal_id, name, unit, amount, grams, quantity_provenance, nutrition_provenance, kcal, created_at) VALUES (1, 'Test powder v2', 'serving', 1, 40, 'user_confirmed', 'user', 110, ?)`, nutInstant)
	var w float64
	if err := database.QueryRow(`SELECT serving_grams FROM health_foods WHERE id = 1`).Scan(&w); err != nil || w != 40 {
		t.Fatalf("the weight did not survive the base build's edit: %v %v", w, err)
	}

	// Backup, verify, restore on a copy, and a second Migrate on it.
	backup := filepath.Join(dir, "backup.db")
	res, err := Backup(filepath.Join(dir, "live.db"), backup)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := Open(backup)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := Migrate(restored, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("migrate on the restored copy: %v", err)
	}
	var rw float64
	var integrity string
	if err := restored.QueryRow(`SELECT serving_grams FROM health_foods WHERE id = 1`).Scan(&rw); err != nil || rw != 40 {
		t.Fatalf("restored weight %v %v", rw, err)
	}
	if err := restored.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity %q %v", integrity, err)
	}
	t.Logf("backup result: %+v; weight kept after base-build edit, backup and restore", res)
}
