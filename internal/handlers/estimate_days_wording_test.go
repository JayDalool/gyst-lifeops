package handlers

import (
	"context"
	"strings"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-333: the week chart and the Plan comparison say "AI" per value. A day
// counts toward the chart note only when its calories include an AI amount,
// and toward each Plan note only when that value does. All values are fictional.
func TestWeekAndPlanSayAIPerValueOnBothPages(t *testing.T) {
	for _, c := range []struct {
		name, prov, mask         string
		week, kcalNote, protNote bool
	}{
		{"fully AI", "ai_estimate", zAllMask, true, true, true},
		{"protein-only AI", "ai_estimate", "ai:protein_g", false, false, true},
		{"owner-typed", "user", "", false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := testHandler(t)
			yesterday := h.Service.Today().AddDate(0, 0, -1).Format("2006-01-02")
			cycle := models.HealthCycle{Title: "Autumn", PrimaryGoal: "Consistency", StartDate: h.Service.Today().AddDate(0, 0, -5).Format("2006-01-02"),
				EndDate: h.Service.Today().AddDate(0, 0, 30).Format("2006-01-02"), DailyCalorieTarget: 2000, ProteinTargetG: 150}
			if err := h.Service.CreateHealthCycle(&cycle); err != nil {
				t.Fatal(err)
			}
			f := zFood(t, h, "photo:bb", "Test goulash", c.prov, c.mask, zN(200, 10, 20, 6))
			g := 100.0
			if _, _, _, err := h.Service.Repo.CreateMealWithItems(context.Background(), repository.DiaryMealInsert{LocalDate: yesterday, MealSlot: "dinner", CreatedVia: "manual",
				IdempotencyKey: strings.Repeat("c", 32), CreatedAt: clock.FormatInstant(h.Service.Now())},
				[]repository.DiaryItemInsert{{FoodID: &f.ID, FoodVersion: &f.Version, Name: "Test goulash", Unit: "g", Amount: g, Grams: &g, QuantityProvenance: "user_confirmed",
					NutritionProv: c.prov, Nutrients: zN(200, 10, 20, 6)}}); err != nil {
				t.Fatal(err)
			}
			nut := estGetPage(t, h, "/health/nutrition")
			if got := strings.Contains(nut, `id="week-estimate"`) && strings.Contains(nut, "Includes AI estimates on 1 of 7 days"); got != c.week {
				t.Errorf("nutrition week note = %v, want %v", got, c.week)
			}
			plan := estGetPage(t, h, "/health/plan")
			if got := strings.Contains(plan, "Calories include AI estimates on 1 of 1 days counted"); got != c.kcalNote {
				t.Errorf("plan calories note = %v, want %v", got, c.kcalNote)
			}
			if got := strings.Contains(plan, "Protein includes AI estimates on 1 of 1 days counted"); got != c.protNote {
				t.Errorf("plan protein note = %v, want %v", got, c.protNote)
			}
			if strings.Contains(strings.ToLower(plan), "fiber include") {
				t.Error("fibre is never AI")
			}
			if !c.kcalNote && !c.protNote && strings.Contains(plan, "AI estimates on") {
				t.Error("owner-typed day labelled on the plan page")
			}
		})
	}
}
