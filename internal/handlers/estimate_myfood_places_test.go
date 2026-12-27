package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// GYST-181 c6, the places TestEstimateLabelsIgnoreMyFoodRows does not reach.
// A My food row (grams from a photo, or by the serving) is the owner's own
// number: it adds no AI count, kcal or protein to any label, and a day with only
// My food rows shows no label at all. Fictional values.

// addMyFoodMeal logs one weighted My food (grams) and one weightless one (by the
// serving) in one photo meal under the given idempotency key.
func addMyFoodMeal(t *testing.T, h *Handler, key string) {
	t.Helper()
	weighted := models.HealthFood{Name: "Test powder", Active: true, Kcal: estCP(100), ProteinG: estCP(20), ServingGrams: estCP(40)}
	loose := models.HealthFood{Name: "Test loose", Active: true, Kcal: estCP(150), ProteinG: estCP(10)}
	for _, f := range []*models.HealthFood{&weighted, &loose} {
		if err := h.Service.Repo.CreateHealthFood(f); err != nil {
			t.Fatal(err)
		}
	}
	items := []services.CameraItem{
		{Name: "Test powder", Grams: 40, AIEstGrams: estCP(40), Nutrients: models.Nutrients{Kcal: estCP(100), ProteinG: estCP(20)}, MyFood: &weighted},
		{Name: "Test loose", Unit: "serving", Servings: 1, Nutrients: models.Nutrients{Kcal: estCP(150), ProteinG: estCP(10)}, MyFood: &loose},
	}
	if _, err := h.Service.AddCameraMeal(context.Background(), services.DiaryActor{}, services.CameraMeal{IdempotencyKey: strings.Repeat(key, 32), MealSlot: "lunch", Items: items}); err != nil {
		t.Fatal(err)
	}
}

func TestEstimateMyFoodRowsLeaveTheRemainingPlacesAlone(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	if _, err := h.Service.AddHealthChecklistItem("Protein", "protein"); err != nil {
		t.Fatal(err)
	}
	addEstimateMeal(t, h, "b", 200) // 10 g protein, still the estimate
	addMyFoodMeal(t, h, "c")
	nut := estGetPage(t, h, "/health/nutrition")
	if s := betweenOn(t, "/health/nutrition", nut, `id="kcal-estimate"`, "</p>"); !strings.Contains(s, "Today&#39;s food includes AI estimates: 1 item, about 200 kcal") {
		t.Errorf("Today's food label changed with My food rows: %q", s)
	}
	if s := betweenOn(t, "/health", estGetPage(t, h, "/health"), `id="checklist-estimate"`, "</p>"); !strings.Contains(s, "Includes AI estimates: about 10 g protein") {
		t.Errorf("checklist protein label changed with My food rows: %q", s)
	}
	// The diary rows of the My foods carry no AI chip and no "about".
	for _, name := range []string{"Test powder", "Test loose"} {
		row := betweenOn(t, "/health/nutrition", nut, name+"</span>", "<form")
		if strings.Contains(row, "AI estimate") || strings.Contains(row, "about") {
			t.Errorf("%s row is labelled as an estimate: %q", name, row)
		}
	}
	if !strings.Contains(estGetPage(t, h, "/today"), "AI estimates included") {
		t.Error("Today tile lost its label because of the AI row")
	}
	view := estTodayView(t, h)
	ai := coachToday(HealthData{Today: view})["calories_kcal"].(map[string]any)["ai_estimated"].(map[string]any)
	if ai["items"] != 1 || ai["kcal"] != metricOrNil(view.Estimated.Kcal) || view.Estimated.Kcal.Value != "200" {
		t.Errorf("coach ai_estimated %v", ai)
	}
	b, err := briefOf(t, h).BriefHealth()
	if err != nil {
		t.Fatal(err)
	}
	if b.FoodAIEstimatedItems == nil || *b.FoodAIEstimatedItems != 1 || *b.FoodAIEstimatedKcal != "200" {
		t.Errorf("brief %+v", b)
	}
}

// A day of My food rows only carries no AI label anywhere.
func TestEstimateMyFoodRowsAloneShowNoLabel(t *testing.T) {
	h, _ := diaryHandlerWithSyncedDay(t)
	if _, err := h.Service.AddHealthChecklistItem("Protein", "protein"); err != nil {
		t.Fatal(err)
	}
	addMyFoodMeal(t, h, "c")
	if estTodayView(t, h).Estimated.Present {
		t.Fatal("My food rows counted as estimates")
	}
	for _, c := range []struct{ page, absent string }{
		{"/health/nutrition", `id="kcal-estimate"`}, {"/health/nutrition", `id="macro-estimate"`}, {"/health/nutrition", `id="diary-estimate"`},
		{"/health", `id="checklist-estimate"`}, {"/health", "AI estimates included"}, {"/today", "AI estimates included"},
	} {
		if strings.Contains(estGetPage(t, h, c.page), c.absent) {
			t.Errorf("%s shows %s for My food rows only", c.page, c.absent)
		}
	}
	b, err := briefOf(t, h).BriefHealth()
	if err != nil {
		t.Fatal(err)
	}
	if b.FoodAIEstimatedItems != nil || b.FoodAIEstimatedKcal != nil || b.FoodAIEstimatedProteinG != nil {
		t.Errorf("brief discloses AI for My food rows: %+v", b)
	}
}

// The plan comparison counts a day as including AI estimates only because of the
// AI row, however many My food rows sit on the same day.
func TestEstimatePlanComparisonIgnoresMyFoodRows(t *testing.T) {
	h := testHandler(t)
	loc := h.Service.Location()
	now := h.Service.Now().In(loc)
	eaten := now.AddDate(0, 0, -2)
	c := models.HealthCycle{Title: "Autumn", PrimaryGoal: "Consistency", StartDate: eaten.AddDate(0, 0, -1).Format("2006-01-02"),
		EndDate: now.AddDate(0, 0, 30).Format("2006-01-02"), DailyCalorieTarget: 2000, ProteinTargetG: 150}
	if err := h.Service.CreateHealthCycle(&c); err != nil {
		t.Fatal(err)
	}
	saved := h.Service.Clock
	noon := time.Date(eaten.Year(), eaten.Month(), eaten.Day(), 12, 0, 0, 0, loc)
	h.Service.Clock = clock.Clock{Now: func() time.Time { return noon }, Loc: loc}
	addMyFoodMeal(t, h, "c")
	h.Service.Clock = saved
	if strings.Contains(estGetPage(t, h, "/health/plan"), "include AI estimates") {
		t.Fatal("plan labelled for My food rows only")
	}
	h.Service.Clock = clock.Clock{Now: func() time.Time { return noon }, Loc: loc}
	addEstimateMeal(t, h, "b", 1800)
	h.Service.Clock = saved
	plan := estGetPage(t, h, "/health/plan")
	for _, want := range []string{"Calories include AI estimates on 1 of 1 days counted", "Protein includes AI estimates on 1 of 1 days counted"} {
		if !strings.Contains(plan, want) {
			t.Errorf("the plan comparison lost %q, or counted the My food rows", want)
		}
	}
}
