package repository

import (
	"context"
	"testing"

	"lifeops-tracker/internal/models"
)

// Codex round b: the day totals and the AI share come from one read snapshot,
// so Estimated is a subset of the total even when a meal is saved between the
// two reads. The seam runs after the first read; a write there (another
// connection, WAL) must show in neither.
func TestDayTotalsAndEstimatedShareOneSnapshot(t *testing.T) {
	r := testRepository(t)
	item := func(kcal float64) DiaryItemInsert {
		return DiaryItemInsert{Name: "Test stew", Unit: "g", Amount: 100, Grams: f64(100), QuantityProvenance: "user_confirmed", NutritionProv: "ai_estimate",
			AIEstGrams: f64(100), AIEst: &models.Nutrients{Kcal: f64(kcal)}, Nutrients: models.Nutrients{Kcal: f64(kcal)}}
	}
	accMeal(t, r, "2026-11-16", "camera", item(200))
	afterDayTotalsRead = func() { accMeal(t, r, "2026-11-16", "camera", item(300)) }
	defer func() { afterDayTotalsRead = nil }()
	got, err := r.NutritionDayTotals("2026-11-16", "2026-11-16")
	if err != nil {
		t.Fatal(err)
	}
	d := got["2026-11-16"]
	if d.Items != 1 || *d.Sum.Kcal != 200 || d.Estimated.Items != 1 || *d.Estimated.Kcal != 200 {
		t.Fatalf("total and estimate disagree: %+v", d)
	}
	afterDayTotalsRead = nil
	again, _ := r.NutritionDayTotals("2026-11-16", "2026-11-16")
	if a := again["2026-11-16"]; a.Items != 2 || *a.Estimated.Kcal != 500 {
		t.Fatalf("second read: %+v", a)
	}
}

// GYST-181 c6: a My food row (provenance user) sits in the day total but never in
// the AI share, so the share stays a subset of the total.
func TestEstimatedShareIgnoresMyFoodRows(t *testing.T) {
	r := testRepository(t)
	ai := DiaryItemInsert{Name: "Test stew", Unit: "g", Amount: 100, Grams: f64(100), QuantityProvenance: "user_confirmed", NutritionProv: "ai_estimate",
		AIEstGrams: f64(100), AIEst: &models.Nutrients{Kcal: f64(200)}, Nutrients: models.Nutrients{Kcal: f64(200)}}
	mine := DiaryItemInsert{Name: "Test loose", Unit: "serving", Amount: 1, QuantityProvenance: "user_confirmed", NutritionProv: "user", Nutrients: models.Nutrients{Kcal: f64(150)}}
	accMeal(t, r, "2026-11-16", "camera", ai, mine)
	got, err := r.NutritionDayTotals("2026-11-16", "2026-11-16")
	if err != nil {
		t.Fatal(err)
	}
	d := got["2026-11-16"]
	if d.Items != 2 || *d.Sum.Kcal != 350 || d.Estimated.Items != 1 || *d.Estimated.Kcal != 200 {
		t.Fatalf("total %+v estimated %+v", d.Sum, d.Estimated)
	}
}

// GYST-181 c3: a meal with two My foods is all or nothing. The second mirror is
// refused by the database (a basis the table does not allow), so the meal, the
// first item and the first mirror version are all rolled back.
func TestMealWithTwoMirroredFoodsIsAllOrNothing(t *testing.T) {
	r := testRepository(t)
	mirror := func(id, basis string) *models.NutritionFood {
		return &models.NutritionFood{Provider: "user", ProviderID: "health_food:" + id, Name: "Test food " + id, NormalizedName: "test food " + id,
			Basis: basis, DataProvenance: "user", Nutrients: models.Nutrients{Kcal: f64(100)}}
	}
	item := func(m *models.NutritionFood) DiaryItemInsert {
		return DiaryItemInsert{Name: m.Name, Unit: "serving", Amount: 1, QuantityProvenance: "user_confirmed", NutritionProv: "user", Nutrients: models.Nutrients{Kcal: f64(100)}, Mirror: m}
	}
	_, _, _, err := r.CreateMealWithItems(context.Background(), DiaryMealInsert{LocalDate: "2026-11-16", MealSlot: "dinner", CreatedVia: "camera",
		IdempotencyKey: "00000000000000000000000000000fa1", CreatedAt: accInstant},
		[]DiaryItemInsert{item(mirror("1", "per_serving")), item(mirror("2", "per_bogus"))})
	if err == nil {
		t.Fatal("the second mirror must fail the meal")
	}
	for table, want := range map[string]int{"nutrition_meals": 0, "nutrition_meal_items": 0, "nutrition_foods": 0} {
		var n int
		if e := r.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); e != nil || n != want {
			t.Errorf("%s has %d rows after the failed meal (%v), want %d", table, n, e, want)
		}
	}
}
