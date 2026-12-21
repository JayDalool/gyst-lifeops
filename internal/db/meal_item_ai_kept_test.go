package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// GYST-195: the four decision columns accept NULL, 0 and 1 only.
func TestMealItemAIKeptChecks(t *testing.T) {
	database, err := Open(filepath.Join(t.TempDir(), "kept.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := Migrate(database, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at) VALUES ('2026-11-16', 'lunch', 'camera', ?, ?)`, strings.Repeat("b", 32), nutInstant); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"ai_kept_kcal", "ai_kept_protein_g", "ai_kept_carbs_g", "ai_kept_fat_g"} {
		ins := `INSERT INTO nutrition_meal_items (meal_id, name, unit, amount, grams, quantity_provenance, nutrition_provenance, created_at, ` + col + `) VALUES (1, 'Test', 'g', 100, 100, 'user_confirmed', 'user', ?, `
		for _, ok := range []string{"NULL", "0", "1"} {
			if _, err := database.Exec(ins+ok+`)`, nutInstant); err != nil {
				t.Errorf("%s=%s refused: %v", col, ok, err)
			}
		}
		for _, bad := range []string{"2", "-1", "0.5", "1.5", "'x'", "X'01'"} {
			if _, err := database.Exec(ins+bad+`)`, nutInstant); err == nil {
				t.Errorf("%s=%s accepted", col, bad)
			}
		}
	}
}
