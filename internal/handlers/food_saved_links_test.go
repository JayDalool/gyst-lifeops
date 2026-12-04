package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// GYST-241: how a photo review links to, swaps to and matches saved foods.
// Fictional foods and numbers; the fake provider only.

// c2 (GYST-236 B5): a row swapped to a food is decided by that food alone, so
// numbers that merely coincide with the photo's estimate are never labelled.
// Red without the link-first branch in models.ItemEstimated.
func TestSwapLabelsFollowTheChosenFoodOnly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Handler) models.NutritionFood
		want  models.EstimatedValues
	}{
		{"owner-typed saved food", func(t *testing.T, h *Handler) models.NutritionFood {
			return zFood(t, h, "photo:bb", "Test pie", "user", "", zN(200, 10, 20, 6))
		}, models.EstimatedValues{}},
		{"database food", func(t *testing.T, h *Handler) models.NutritionFood {
			f, err := h.Service.Repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{Provider: "cnf", ProviderID: "7", Name: "Test pie", NormalizedName: "test pie",
				Basis: "per_100g", Nutrients: zN(200, 10, 20, 6), DataProvenance: "database", DatasetVersion: "cnf-2026"}, "2026-12-02T10:00:00.000000000Z")
			if err != nil {
				t.Fatal(err)
			}
			return f
		}, models.EstimatedValues{}},
		{"one-value AI food", func(t *testing.T, h *Handler) models.NutritionFood {
			return zFood(t, h, "photo:cc", "Test pie", "ai_estimate", "ai:protein_g", zN(200, 10, 20, 6))
		}, models.EstimatedValues{ProteinG: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := diaryHandlerWithSyncedDay(t)
			f := tc.setup(t, h)
			// The photo's estimate for 200 g is exactly this food's numbers at 200 g.
			rv := zReview(t, h, zStew("test stew"))
			per := f.Nutrients
			body := zConfirmBody(rv.Nonce, fmt.Sprintf("nf:%d", f.ID), "Test pie", 200, models.Nutrients{
				Kcal: gramsPtr(*per.Kcal * 2), ProteinG: gramsPtr(*per.ProteinG * 2), CarbsG: gramsPtr(*per.CarbsG * 2), FatG: gramsPtr(*per.FatG * 2)})
			if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			it := liveItems(t, h)[0]
			if it.Estimated() != tc.want {
				t.Fatalf("row labels %+v, want %+v", it.Estimated(), tc.want)
			}
			view := estTodayView(t, h)
			if view.Estimated.Present != tc.want.Any() {
				t.Errorf("day total labelled = %v, want %v", view.Estimated.Present, tc.want.Any())
			}
			cal := coachToday(HealthData{Today: view})["calories_kcal"].(map[string]any)
			if _, has := cal["ai_estimated"]; has != tc.want.Any() {
				t.Errorf("coach labelled = %v, want %v", has, tc.want.Any())
			}
		})
	}
}

func rowsWritten(t *testing.T, h *Handler) int { t.Helper(); return len(liveItems(t, h)) }

// c2 (GYST-236 B2, B3): a saved food changed, made Inactive or typed over while
// the review is open still links to the version the review showed; a row that
// matched an AI food and arrives without a link is refused and nothing is saved.
// Red without the stale-saved branch in linkPrefill, the aiFood check, or the
// idx check.
func TestStaleAndMissingLinksOfSavedFoods(t *testing.T) {
	ctx := context.Background()
	review := func(h *Handler) (photoReview, models.NutritionFood) {
		f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", "ai:kcal,protein_g", zN(200, 10, 20, 6))
		rv := zReview(t, h, zStew("test goulash"))
		if rv.Items[0].Match == nil || rv.Items[0].Match.Ref != fmt.Sprintf("nf:%d", f.ID) {
			t.Fatalf("no match: %+v", rv.Items[0].Match)
		}
		return rv, f
	}
	good := func(rv photoReview, f models.NutritionFood) string {
		return zConfirmBody(rv.Nonce, fmt.Sprintf("nf:%d", f.ID), "Test goulash", 100, zN(200, 10, 20, 6))
	}
	edit := func(h *Handler, f models.NutritionFood, mutate func(*services.SavedFoodForm)) models.NutritionFood {
		in := services.SavedFoodFormOf(f)
		mutate(&in)
		out, err := h.Service.EditSavedFood(ctx, services.DiaryActor{}, f.ID, in)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, mutate := range map[string]func(*services.SavedFoodForm){
		"changed":   func(in *services.SavedFoodForm) { in.Kcal = "250" },
		"inactive":  func(in *services.SavedFoodForm) { in.Active = "0" },
		"typedOver": func(in *services.SavedFoodForm) { in.Kcal, in.Protein = "201", "11" },
	} {
		t.Run(name, func(t *testing.T) {
			h := testHandler(t)
			rv, f := review(h)
			edit(h, f, mutate)
			if w := cameraConfirmDo(h, good(rv, f), nil); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			it := liveItems(t, h)[0]
			if it.FoodID == nil || *it.FoodID != f.ID || *it.FoodVersion != f.Version {
				t.Fatalf("row not linked to the version the review showed: %+v", it)
			}
			if got := it.Estimated(); got != (models.EstimatedValues{Kcal: true, ProteinG: true}) {
				t.Fatalf("labelled %+v by the shown version's mask", got)
			}
		})
	}
	t.Run("missing link", func(t *testing.T) {
		h := testHandler(t)
		rv, f := review(h)
		stale := seedStaleDatabaseRef(t, h)
		for name, ref := range map[string]string{"no ref": "", "unknown ref": "nf:99999", "stale database ref": stale} {
			body := zConfirmBody(rv.Nonce, ref, "Test goulash", 100, zN(200, 10, 20, 6))
			if w := cameraConfirmDo(h, body, nil); w.Code != http.StatusBadRequest {
				t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
			}
			if rowsWritten(t, h) != 0 {
				t.Fatalf("%s: a refused review wrote rows", name)
			}
		}
		// The nonce is fresh again: the right ref saves.
		if w := cameraConfirmDo(h, good(rv, f), nil); w.Code != 200 || rowsWritten(t, h) != 1 {
			t.Fatalf("retry: %d", w.Code)
		}
	})
	t.Run("a row that never matched an AI food keeps the old rule", func(t *testing.T) {
		h := testHandler(t)
		rv := zReview(t, h, zStew("test stew"))
		body := zConfirmBody(rv.Nonce, "nf:99999", "Test stew", 200, zN(400, 20, 40, 12))
		if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
			t.Fatalf("unknown ref on an estimate row: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("idx out of range", func(t *testing.T) {
		h := testHandler(t)
		for _, idx := range []int{-1, 77} {
			rv := zReview(t, h, zStew("test stew"))
			body := strings.Replace(zConfirmBody(rv.Nonce, "", "Test stew", 200, zN(400, 20, 40, 12)), `"idx":0`, fmt.Sprintf(`"idx":%d`, idx), 1)
			if w := cameraConfirmDo(h, body, nil); w.Code != http.StatusBadRequest || rowsWritten(t, h) != 0 {
				t.Errorf("idx %d: %d", idx, w.Code)
			}
		}
	})
}

// A database food whose version was replaced while the review was open still
// unlinks, as before (TestCameraUntouchedPrefillKeepsFoodProvenance).
func seedStaleDatabaseRef(t *testing.T, h *Handler) string {
	t.Helper()
	seedDatabaseFood(t, h, "cnf", "55", "Test stale food", 100)
	got, _ := h.Service.Repo.GramScalableFoodsByName([]string{"test stale food"})
	old := got[0]
	seedDatabaseFood(t, h, "cnf", "55", "Test stale food", 120) // a new version supersedes it
	return fmt.Sprintf("nf:%d", old.ID)
}

// c3: only the AI values are flagged, and an owner-typed saved food carries no
// AI word anywhere: the list says "My foods" and the match has no flags.
func TestOwnerTypedSavedFoodCarriesNoAIWords(t *testing.T) {
	h := testHandler(t)
	zFood(t, h, "photo:bb", "Test pie", "user", "", zN(200, 10, 20, 6))
	var list []photoMatch
	if err := json.Unmarshal(foodsPost(h, `{"q":"pie"}`, nil).Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}
	if list[0].Source != "My foods" || list[0].AI != nil {
		t.Fatalf("%+v", list[0])
	}
	page, _, _ := itemsSearch(t, h, "pie")
	if !strings.Contains(page, "per 100 g · 200 kcal · My foods<") || strings.Contains(page, "about 200 kcal") || strings.Contains(page, "· My foods, AI") {
		t.Fatalf("diary search shows AI words for an owner-typed food")
	}
	// A partly typed food names its AI values.
	zFood(t, h, "photo:cc", "Test tart", "ai_estimate", "ai:protein_g", zN(200, 10, 20, 6))
	page, _, _ = itemsSearch(t, h, "tart")
	if !strings.Contains(page, "per 100 g · 200 kcal · My foods, AI estimate (AI: protein)") || strings.Contains(page, "about 200 kcal") {
		t.Fatalf("a partly AI food is not named per value")
	}
}

// c4 (Q2, 19A F8): the photo match order. An owner-typed saved food first, a
// database food (every name form) next, an AI-saved food last, and a saved
// food only on the photo's own whole name. Red without the matchFood order.
func TestPhotoMatchOrderWithSavedFoods(t *testing.T) {
	h := testHandler(t)
	zFood(t, h, "photo:cc", "Test millet", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	if m := photoMatchFor(t, h, "test millet"); m == nil || m.Source != "My foods, AI estimate" {
		t.Fatalf("an AI-saved food alone: %+v", m)
	}
	if m := photoMatchFor(t, h, "test millets"); m != nil {
		t.Fatalf("a saved food matched a plural form: %+v", m)
	}
	if m := photoMatchFor(t, h, "millet"); m != nil {
		t.Fatalf("a saved food matched a partial name: %+v", m)
	}
	seedDatabaseFood(t, h, "usda_fdc", "m1", "Test millet, nfs", 120)
	if m := photoMatchFor(t, h, "test millet"); m == nil || m.Name != "Test millet, nfs" || m.Source != "database" {
		t.Fatalf("database (nfs form) must beat an AI-saved food: %+v", m)
	}
	zFood(t, h, "photo:dd", "Test millet", "user", "", zN(90, 1, 1, 1))
	if m := photoMatchFor(t, h, "test millet"); m == nil || m.Source != "My foods" || m.Name != "Test millet" {
		t.Fatalf("an owner-typed saved food must come first: %+v", m)
	}
	// The same name as a database food: the database wins the photo, both are
	// in the Add list, the database one first.
	seedDatabaseFood(t, h, "usda_fdc", "o1", "Test oats", 380)
	zFood(t, h, "photo:ee", "Test oats", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	if m := photoMatchFor(t, h, "test oats"); m == nil || m.Source != "database" {
		t.Fatalf("same name: %+v", m)
	}
	got, err := h.Service.SearchFoods(context.Background(), "test oats")
	if err != nil || len(got) != 2 || got[0].SavedFood() || !got[1].SavedFood() {
		t.Fatalf("Add list order %v %v", got, err)
	}
}

// c4: in the Swap list, 25 My foods and 16,000 database foods do not hide an
// exact-name AI-saved food (within 20 in Add, within 8 in Swap).
func TestSavedFoodFoundAmongSixteenThousand(t *testing.T) {
	h := testHandler(t)
	var foods []models.NutritionFood
	for i := 0; i < 16000; i++ {
		n := fmt.Sprintf("Zqx stew style %05d", i)
		if i%40 == 0 {
			n = fmt.Sprintf("Zqx stew, number %05d", i)
		}
		foods = append(foods, models.NutritionFood{Provider: "cnf", ProviderID: fmt.Sprint(i), Name: n, NormalizedName: strings.ToLower(n), Basis: "per_100g",
			Nutrients: zN(1, 1, 1, 1), DataProvenance: "database", DatasetVersion: "cnf-2026"})
	}
	if _, err := h.Service.Repo.ApplyNutritionFoodBatch(context.Background(), foods, "2026-12-02T10:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	zFood(t, h, "photo:aa", "Zqx stew", "ai_estimate", zAllMask, zN(200, 10, 20, 6))
	for i := 0; i < 25; i++ {
		itemsAddFood(t, h, fmt.Sprintf("My zqx stew %02d", i), gramsPtr(100))
	}
	got, err := h.Service.SearchFoods(context.Background(), "zqx stew")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range got {
		found = found || (f.SavedFood() && f.NormalizedName == "zqx stew")
	}
	if len(got) > 20 || !found {
		t.Fatalf("Add: %d results, exact-name saved food found = %v", len(got), found)
	}
	var res []photoMatch
	if err := json.Unmarshal(foodsPost(h, `{"q":"zqx stew"}`, nil).Body.Bytes(), &res); err != nil || len(res) == 0 || len(res) > 8 {
		t.Fatalf("Swap %v %v", len(res), err)
	}
	foundSwap := false
	for _, m := range res {
		foundSwap = foundSwap || m.AI != nil
	}
	if !foundSwap {
		t.Fatal("the exact-name saved food is not in Swap's 8")
	}
	// A partial query: no AI-saved food above a database food of its tier.
	res = nil
	_ = json.Unmarshal(foodsPost(h, `{"q":"zqx"}`, nil).Body.Bytes(), &res)
	for _, m := range res {
		if m.AI != nil {
			t.Error("an AI food above database foods of its tier for a partial query")
		}
	}
}

// c7 (T12): a linked saved food at full precision with one NULL: the review's
// save stores 0.1, the diary's Add stores 0.01, and the NULL stays NULL in the
// row, the day's gaps and the edit page. Red without RoundNutrients on the linked path.
func TestSavedFoodRoundingAndNullAcrossPaths(t *testing.T) {
	h := testHandler(t)
	n := models.Nutrients{Kcal: gramsPtr(133.33333333333334), ProteinG: gramsPtr(0.04), CarbsG: gramsPtr(20)} // fat unknown
	f := zFood(t, h, "photo:aa", "Test goulash", "ai_estimate", zAllMask, n)
	rv := zReview(t, h, zStew("test goulash"))
	m := rv.Items[0].Match
	if m == nil || m.Per100.FatG != nil {
		t.Fatalf("match %+v", m)
	}
	// What the review shows for 100 g (the script rounds to 0.1) is posted back.
	body := zConfirmBody(rv.Nonce, m.Ref, "Test goulash", 100, models.Nutrients{Kcal: gramsPtr(133.3), ProteinG: gramsPtr(0), CarbsG: gramsPtr(20)})
	if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if _, err := h.Service.AddDiaryItem(context.Background(), services.DiaryActor{}, models.NewDiaryItem{IdempotencyKey: strings.Repeat("c", 32), MealSlot: "dinner", FoodID: f.ID, Unit: "g", Amount: 100}); err != nil {
		t.Fatal(err)
	}
	var review, add *models.DiaryItem
	for _, it := range liveItems(t, h) {
		it := it
		if it.CreatedVia == "camera" {
			review = &it
		} else {
			add = &it
		}
	}
	if review == nil || add == nil {
		t.Fatal("rows missing")
	}
	if *review.Kcal != 133.3 || *review.ProteinG != 0 || *review.CarbsG != 20 {
		t.Errorf("review path stores %v %v %v, want 0.1 rounding", *review.Kcal, *review.ProteinG, *review.CarbsG)
	}
	if *add.Kcal != 133.33 || *add.ProteinG != 0.04 {
		t.Errorf("Add path stores %v %v, want 0.01 rounding", *add.Kcal, *add.ProteinG)
	}
	if review.FatG != nil || add.FatG != nil {
		t.Error("an unknown fat became a number")
	}
	in, err := h.Service.DayIntake(h.Service.TodayString())
	if err != nil || in.Missing.FatG != 2 || in.Counted.FatG != nil {
		t.Fatalf("day gaps %+v %v", in.Missing, in.Counted.FatG)
	}
	edit := estGetPage(t, h, fmt.Sprintf("/health/foods/saved/%d", f.ID))
	for _, want := range []string{`value="133.33333333333334"`, `value="0.04"`, `name="fat" type="text" inputmode="decimal" autocomplete="off" value=""`} {
		if !strings.Contains(edit, want) {
			t.Errorf("edit page lacks %s", want)
		}
	}
}
