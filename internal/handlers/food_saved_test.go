package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-241 (part A of GYST-236): saved photo foods. Every food, name and number
// here is fictional, and the photo provider is the fake one.

const zAllMask = "ai:kcal,protein_g,carbs_g,fat_g"

func zN(k, p, c, f float64) models.Nutrients {
	return models.Nutrients{Kcal: &k, ProteinG: &p, CarbsG: &c, FatG: &f}
}

// zFood writes a saved food the way part B will: provider user, provider_id
// "photo:...", the mask in dataset_version, written by models.FoodAIMask.
func zFood(t *testing.T, h *Handler, id, name, prov, mask string, n models.Nutrients) models.NutritionFood {
	t.Helper()
	f, err := h.Service.Repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{Provider: "user", ProviderID: id, Name: name,
		NormalizedName: services.NormalizeFoodName(name), Basis: "per_100g", Nutrients: n, DataProvenance: prov, DatasetVersion: mask}, clock.FormatInstant(h.Service.Now()))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func zStew(name string) healthcoach.FoodPhotoResult {
	return healthcoach.FoodPhotoResult{Items: []healthcoach.FoodPhotoItem{{Name: name, Role: "main", EstGrams: gramsPtr(200), Confidence: 0.9, Visible: true,
		Est: &healthcoach.FoodEstimate{Kcal: 400, ProteinG: 20, CarbsG: 40, FatG: 12}}}, Uncertainties: []string{}, Questions: []string{}}
}

func zReview(t *testing.T, h *Handler, res healthcoach.FoodPhotoResult) photoReview {
	t.Helper()
	h.photoLimit = coachLimiter{} // the analyze route is rate limited; the rules here are not
	return cameraAnalyze(t, h, res)
}

func zConfirmBody(nonce, ref, name string, grams float64, n models.Nutrients) string {
	f := func(v *float64) string {
		if v == nil {
			return "null"
		}
		return fmt.Sprint(*v)
	}
	return fmt.Sprintf(`{"nonce":"%s","slot":"dinner","items":[{"idx":0,"food_ref":"%s","name":"%s","grams":%v,"kcal":%s,"protein_g":%s,"carbs_g":%s,"fat_g":%s}]}`,
		nonce, ref, name, grams, f(n.Kcal), f(n.ProteinG), f(n.CarbsG), f(n.FatG))
}

func zAIFlags(e models.EstimatedValues) map[string]bool {
	if !e.Any() {
		return nil
	}
	return map[string]bool{"kcal": e.Kcal, "protein_g": e.ProteinG, "carbs_g": e.CarbsG, "fat_g": e.FatG}
}

// c1: ONE saved-AI-food fixture, logged by diary Add, by the photo match and by
// Swap, plus a past day; every screen that shows a food number is checked from
// that one fixture, and the same test then changes the fixture's mask (the one
// thing it changes) and checks them all again. A new surface that reads food
// numbers another way has to be added here. Red when any of these is removed:
// the link branch in ItemEstimated, the join in diaryItemSelect or addEstimated,
// addEstimated's filter, foodSource, the match flags, the list label.
func TestSavedFoodLabelledOnEverySurface(t *testing.T) {
	for _, mask := range []string{zAllMask, "ai:protein_g", "ai:fat_g", "junk"} {
		t.Run(mask, func(t *testing.T) {
			h := testHandler(t)
			date := h.Service.TodayString()
			yesterday := h.Service.Today().AddDate(0, 0, -1).Format("2006-01-02")
			cycle := models.HealthCycle{Title: "Autumn", PrimaryGoal: "Consistency", StartDate: h.Service.Today().AddDate(0, 0, -5).Format("2006-01-02"),
				EndDate: h.Service.Today().AddDate(0, 0, 30).Format("2006-01-02"), DailyCalorieTarget: 2000, ProteinTargetG: 150}
			if err := h.Service.CreateHealthCycle(&cycle); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Service.AddHealthChecklistItem("Protein target", "protein"); err != nil {
				t.Fatal(err)
			}
			f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", mask, zN(200, 10, 20, 6))
			ref := fmt.Sprintf("nf:%d", f.ID)
			want := f.Estimated() // the one rule; what it says for this fixture is checked in the models tests
			labelled := want.Any()

			// 1. the diary's Add, 2. the photo match, 3. Swap onto an estimate row.
			if _, err := h.Service.AddDiaryItem(context.Background(), services.DiaryActor{}, models.NewDiaryItem{IdempotencyKey: strings.Repeat("a", 32), MealSlot: "dinner", FoodID: f.ID, Unit: "g", Amount: 100}); err != nil {
				t.Fatal(err)
			}
			rv := zReview(t, h, zStew("test goulash"))
			m := rv.Items[0].Match
			if m == nil || m.Ref != ref || m.Source != "My foods, AI estimate" || rv.Items[0].Est != nil {
				t.Fatalf("match %+v", m)
			}
			if fmt.Sprint(m.AI) != fmt.Sprint(zAIFlags(want)) {
				t.Errorf("match flags %v, want %v", m.AI, zAIFlags(want))
			}
			if w := cameraConfirmDo(h, zConfirmBody(rv.Nonce, ref, "Test goulash", 100, zN(200, 10, 20, 6)), nil); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			rv = zReview(t, h, zStew("test stew")) // no match: an estimate row, then Swap
			if rv.Items[0].Match != nil {
				t.Fatal("unexpected match")
			}
			if w := cameraConfirmDo(h, zConfirmBody(rv.Nonce, ref, "Test goulash", 100, zN(200, 10, 20, 6)), nil); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			// a past complete day, for the Plan page
			g := 100.0
			if _, _, _, err := h.Service.Repo.CreateMealWithItems(context.Background(), repository.DiaryMealInsert{LocalDate: yesterday, MealSlot: "dinner", CreatedVia: "manual",
				IdempotencyKey: strings.Repeat("b", 32), CreatedAt: clock.FormatInstant(h.Service.Now())},
				[]repository.DiaryItemInsert{{FoodID: &f.ID, FoodVersion: &f.Version, Name: "Test goulash", Unit: "g", Amount: g, Grams: &g, QuantityProvenance: "user_confirmed",
					NutritionProv: "ai_estimate", Nutrients: zN(200, 10, 20, 6)}}); err != nil {
				t.Fatal(err)
			}

			// rows
			items, err := h.Service.ListDiaryItems(date)
			if err != nil || len(items) != 3 {
				t.Fatalf("rows %d %v", len(items), err)
			}
			for i, it := range items {
				if it.Estimated() != want {
					t.Errorf("row %d (%s) labels %+v, want %+v", i, it.NutritionProvenance, it.Estimated(), want)
				}
			}
			// day total, Today, Nutrition, Health
			view := estTodayView(t, h)
			if view.Estimated.Items != btoi(labelled)*3 || view.Estimated.Kcal.Present != want.Kcal || view.Estimated.ProteinG.Present != want.ProteinG {
				t.Errorf("day total %+v", view.Estimated)
			}
			for _, p := range []string{"/health/nutrition", "/health"} {
				if got := strings.Contains(strings.ToLower(estGetPage(t, h, p)), "includes ai estimate"); got != labelled {
					t.Errorf("%s labelled = %v, want %v", p, got, labelled)
				}
			}
			todayPage := estGetPage(t, h, "/today")
			const todayLabel = ">Food target minus consumed · AI estimates included</p>"
			if got := strings.Contains(todayPage, todayLabel); got != want.Kcal {
				t.Errorf("/today: AI tile wording = %v, want %v", got, want.Kcal)
			}
			if !want.Kcal {
				lower := strings.ToLower(todayPage)
				if strings.Contains(lower, "includes ai estimate") || strings.Contains(lower, "ai estimates included") {
					t.Errorf("/today: AI wording on an unlabelled food")
				}
			}
			// checklist row: protein only
			if got := strings.Contains(estGetPage(t, h, "/health"), `id="checklist-estimate"`); got != want.ProteinG {
				t.Errorf("checklist row labelled = %v, want %v", got, want.ProteinG)
			}
			// Coach, the Coach's checklist tool and the brief
			cal := coachToday(HealthData{Today: view})["calories_kcal"].(map[string]any)
			ai, has := cal["ai_estimated"].(map[string]any)
			if has != labelled {
				t.Fatalf("coach ai_estimated present = %v, want %v", has, labelled)
			}
			if has && (ai["items"] != 3 || (ai["kcal"] != nil) != want.Kcal || (ai["protein_g"] != nil) != want.ProteinG) {
				t.Errorf("coach %v", ai)
			}
			if _, got := mustChecklist(t, h)["ai_estimated"]; got != want.ProteinG {
				t.Errorf("coach checklist tool labelled = %v, want %v", got, want.ProteinG)
			}
			b, err := briefOf(t, h).BriefHealth()
			if err != nil {
				t.Fatal(err)
			}
			if (b.FoodAIEstimatedItems != nil) != labelled || (labelled && *b.FoodAIEstimatedItems != 3) {
				t.Errorf("brief items %v", b.FoodAIEstimatedItems)
			}
			// the real Plan page, with a cycle and a past complete day
			plan := estGetPage(t, h, "/health/plan")
			if got := strings.Contains(plan, "Calories include AI estimates on 1 of 1 days counted"); got != want.Kcal {
				t.Errorf("Plan page calories note = %v, want %v", got, want.Kcal)
			}
			if got := strings.Contains(plan, "Protein includes AI estimates on 1 of 1 days counted"); got != want.ProteinG {
				t.Errorf("Plan page protein note = %v, want %v", got, want.ProteinG)
			}
			// Swap/Add list and the diary search
			var list []photoMatch
			if err := json.Unmarshal(foodsPost(h, `{"q":"goulash"}`, nil).Body.Bytes(), &list); err != nil || len(list) != 1 {
				t.Fatalf("list %v %v", list, err)
			}
			if list[0].Source != "My foods, AI estimate" || fmt.Sprint(list[0].AI) != fmt.Sprint(zAIFlags(want)) {
				t.Errorf("Swap/Add list %+v", list[0])
			}
			page, _, _ := itemsSearch(t, h, "goulash")
			if !strings.Contains(page, "My foods, AI estimate") {
				t.Error("diary search lacks the source text")
			}
			if got := strings.Contains(page, "per 100 g · about 200 kcal · My foods, AI estimate"); got != want.Kcal {
				t.Errorf("diary search 'about 200 kcal' = %v, want %v", got, want.Kcal)
			}
			// My foods and the edit page
			foods := estGetPage(t, h, "/health/foods")
			if !strings.Contains(foods, "Saved from photos") || !strings.Contains(foods, "My foods, AI estimate") || strings.Contains(foods, "per 100 g · about 200 kcal · My foods, AI estimate") != want.Kcal {
				t.Errorf("My foods list is not labelled per value")
			}
			edit := estGetPage(t, h, fmt.Sprintf("/health/foods/saved/%d", f.ID))
			if got := strings.Count(edit, "(AI estimate)"); got != btoi(want.Kcal)+btoi(want.ProteinG)+btoi(want.CarbsG)+btoi(want.FatG) {
				t.Errorf("edit page has %d AI labels for %+v", got, want)
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

var _ = []interface{}{httptest.NewRecorder, http.StatusOK, url.Values{}}
