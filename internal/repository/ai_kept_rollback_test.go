package repository

import (
	"database/sql"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/models"
)

// GYST-195 rollback: the previous binary (no ai_kept_* in its INSERT or SELECT)
// and the new one share one database file, alternating, with Migrate run again
// in between. The previous binary is simulated by its own SQL and by
// models.EstimateHolds, the only rule it had.

const prevInsert = `INSERT INTO nutrition_meal_items (meal_id, name, unit, amount, grams, quantity_provenance, nutrition_provenance,
 kcal, protein_g, ai_est_grams, ai_est_kcal, ai_est_protein_g, created_at) VALUES (?, 'Previous row', 'g', 50, 50, 'user_confirmed', 'user', 500, 20, 100, 1000, 40, ?)`

// prevLabels is what the previous binary shows for a row: its SELECT names no
// ai_kept_* column, and the label is EstimateHolds alone.
func prevLabels(t *testing.T, db *sql.DB, name string) (kcal, protein bool) {
	t.Helper()
	var grams, base, k, p, ek, ep *float64
	if err := db.QueryRow(`SELECT grams, ai_est_grams, kcal, protein_g, ai_est_kcal, ai_est_protein_g FROM nutrition_meal_items WHERE name = ?`, name).
		Scan(&grams, &base, &k, &p, &ek, &ep); err != nil {
		t.Fatal(err)
	}
	return models.EstimateHolds(k, ek, *grams, *base), models.EstimateHolds(p, ep, *grams, *base)
}

func keptCols(t *testing.T, db *sql.DB, name string) [4]sql.NullInt64 {
	t.Helper()
	var k [4]sql.NullInt64
	if err := db.QueryRow(`SELECT ai_kept_kcal, ai_kept_protein_g, ai_kept_carbs_g, ai_kept_fat_g FROM nutrition_meal_items WHERE name = ?`, name).
		Scan(&k[0], &k[1], &k[2], &k[3]); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRollbackTwoBinariesShareOneDatabase(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	migrations := filepath.Join("..", "..", "migrations")
	if err := db.Migrate(database, migrations); err != nil {
		t.Fatal(err)
	}
	r := New(database)

	// New binary: a typed kcal equal to the rescaled estimate (decision 0), an
	// untouched protein (decision 1).
	newItem := DiaryItemInsert{Name: "Test stew", Unit: "g", Amount: 50, Grams: f64(50), QuantityProvenance: "user_confirmed", NutritionProv: "user",
		AIEstGrams: f64(100), AIEst: &models.Nutrients{Kcal: f64(1000), ProteinG: f64(40)}, Nutrients: models.Nutrients{Kcal: f64(500), ProteinG: f64(20)},
		AIKept: models.AIKept{Kcal: i64(0), ProteinG: i64(1)}}
	mealID, _ := accMeal(t, r, "2026-11-16", "camera", newItem)

	check := func(stage string) {
		t.Helper()
		// Previous binary: labels as before, whatever the new columns hold.
		if k, p := prevLabels(t, database, "Test stew"); !k || !p {
			t.Errorf("%s: previous binary labels (kcal %v, protein %v), want both as before", stage, k, p)
		}
		if k, p := prevLabels(t, database, "Previous row"); !k || !p {
			t.Errorf("%s: previous row labels %v %v", stage, k, p)
		}
		// New binary: the stored decision wins, a row without one uses the old rule.
		items, err := r.ListDiaryItems("2026-11-16")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]models.EstimatedValues{}
		for _, it := range items {
			got[it.Name] = it.Estimated()
		}
		if e := got["Test stew"]; e.Kcal || !e.ProteinG {
			t.Errorf("%s: new binary labels the new row %+v, want protein only", stage, e)
		}
		if e := got["Previous row"]; !e.Kcal || !e.ProteinG {
			t.Errorf("%s: new binary labels the previous row %+v, want both (old rule)", stage, e)
		}
		// The previous binary never writes the new columns; the new row keeps its decision.
		if k := keptCols(t, database, "Previous row"); k[0].Valid || k[1].Valid || k[2].Valid || k[3].Valid {
			t.Errorf("%s: previous row has a decision: %v", stage, k)
		}
		if k := keptCols(t, database, "Test stew"); !k[0].Valid || k[0].Int64 != 0 || !k[1].Valid || k[1].Int64 != 1 || k[2].Valid || k[3].Valid {
			t.Errorf("%s: new row decision changed: %v", stage, k)
		}
		var integrity string
		if err := database.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
			t.Errorf("%s: integrity_check %q %v", stage, integrity, err)
		}
		fk, err := database.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatal(err)
		}
		defer fk.Close()
		if fk.Next() {
			t.Errorf("%s: foreign_key_check reports a violation", stage)
		}
	}

	// previous binary writes after the migration, with its own INSERT
	if _, err := database.Exec(prevInsert, mealID, "2026-11-16T15:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	check("previous after new")
	// new binary starts again: Migrate is a no-op and nothing is rewritten
	if err := db.Migrate(database, migrations); err != nil {
		t.Fatal(err)
	}
	check("new again")
	// previous binary again, including its UPDATE of grams and amounts only
	if _, err := database.Exec(`UPDATE nutrition_meal_items SET amount = amount, grams = grams WHERE name = 'Test stew'`); err != nil {
		t.Fatal(err)
	}
	check("previous again")
}

func i64(v int64) *int64 { return &v }
