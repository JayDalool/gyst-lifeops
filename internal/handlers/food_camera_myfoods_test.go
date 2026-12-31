package handlers

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
)

// GYST-181: My foods in the food photo. A weighted food is matched and swapped
// by grams; a weightless one is offered by the serving only. Fictional values.

func id64(i int64) string { return strconv.FormatInt(i, 10) }

func addMyFood(t *testing.T, h *Handler, name string, grams, kcal *float64, active bool) int64 {
	t.Helper()
	f := models.HealthFood{Name: name, Serving: "1 scoop", Kcal: kcal, ProteinG: gramsPtr(20), ServingGrams: grams, Active: active}
	if err := h.Service.Repo.CreateHealthFood(&f); err != nil {
		t.Fatal(err)
	}
	return f.ID
}

func swapSearch(t *testing.T, h *Handler, q string) []photoMatch {
	t.Helper()
	w := foodsPost(h, `{"q":"`+q+`"}`, nil)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var out []photoMatch
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPhotoMatchTakesAWeightedMyFoodByGrams(t *testing.T) {
	h := testHandler(t)
	seedDatabaseFood(t, h, "usda_fdc", "1", "Test powder", 500)
	addMyFood(t, h, "Test powder", gramsPtr(40), gramsPtr(100), true) // 250 kcal per 100 g
	m := photoMatchFor(t, h, "test powder")
	if m == nil || m.Source != "My foods" || !strings.HasPrefix(m.Ref, "hf:") || *m.Per100.Kcal != 250 || *m.Per100.ProteinG != 50 {
		t.Fatalf("a weighted My food outranks the database row of that name: %+v", m)
	}
}

func TestPhotoMatchSkipsWeightlessKcalUnknownAndInactiveMyFoods(t *testing.T) {
	h := testHandler(t)
	addMyFood(t, h, "Test none", nil, gramsPtr(100), true)
	addMyFood(t, h, "Test nokcal", gramsPtr(40), nil, true)
	addMyFood(t, h, "Test off", gramsPtr(40), gramsPtr(100), false)
	for _, n := range []string{"test none", "test nokcal", "test off"} {
		if m := photoMatchFor(t, h, n); m != nil {
			t.Errorf("%s was auto-matched: %+v", n, m)
		}
	}
}

func TestSwapListsMyFoodsFirstByGramsOrServing(t *testing.T) {
	h := testHandler(t)
	seedDatabaseFood(t, h, "usda_fdc", "1", "Zqx database oats", 380)
	addMyFood(t, h, "Zqx weighted oats", gramsPtr(40), gramsPtr(100), true)
	addMyFood(t, h, "Zqx loose oats", nil, gramsPtr(150), true)
	addMyFood(t, h, "Zqx nokcal oats", gramsPtr(40), nil, true)
	addMyFood(t, h, "Zqx off oats", gramsPtr(40), gramsPtr(100), false)
	got := swapSearch(t, h, "zqx")
	if len(got) != 3 || got[2].Source != "database" {
		t.Fatalf("My foods first, ineligible left out: %+v", got)
	}
	by := map[string]photoMatch{}
	for _, m := range got {
		by[m.Name] = m
	}
	if m := by["Zqx weighted oats"]; m.Unit != "" || *m.Per100.Kcal != 250 {
		t.Errorf("weighted: %+v", m)
	}
	if m := by["Zqx loose oats"]; m.Unit != "serving" || m.PerServing == nil || *m.PerServing.Kcal != 150 || !strings.Contains(m.Note, "No serving weight yet") || m.Per100.Any() {
		t.Errorf("weightless: %+v", m)
	}
}

func TestSwapFiltersBeforeTheCapOfEight(t *testing.T) {
	h := testHandler(t)
	for i := 0; i < 12; i++ { // ineligible rows sort first by name
		addMyFood(t, h, "Zqy a"+strings.Repeat("a", i), gramsPtr(40), nil, true)
	}
	addMyFood(t, h, "Zqy zeta", gramsPtr(40), gramsPtr(100), true)
	got := swapSearch(t, h, "zqy")
	if len(got) != 1 || got[0].Name != "Zqy zeta" {
		t.Fatalf("%+v", got)
	}
}

func myFoodConfirm(h *Handler, nonce, item string) string {
	return `{"nonce":"` + nonce + `","slot":"dinner","items":[` + item + `]}`
}

func newReview(t *testing.T, h *Handler) photoReview {
	return cameraAnalyze(t, h, healthcoach.FoodPhotoResult{Items: []healthcoach.FoodPhotoItem{{Name: "test rice", Role: "side", EstGrams: gramsPtr(150), Confidence: 0.9, Visible: true}},
		Uncertainties: []string{}, Questions: []string{}})
}

func TestConfirmSavesAWeightedMyFoodByGramsAndWritesTheMirror(t *testing.T) {
	h := testHandler(t)
	id := addMyFood(t, h, "Test powder", gramsPtr(40), gramsPtr(100), true) // 250 kcal / 100 g
	rv := newReview(t, h)
	ref := `"food_ref":"hf:` + id64(id) + `"`
	// 150 g of 250 kcal per 100 g = 375.
	w := cameraConfirmDo(h, myFoodConfirm(h, rv.Nonce, `{`+ref+`,"idx":0,"name":"Test powder","grams":150,"kcal":375}`), nil)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	it := liveItems(t, h)[0]
	if it.Unit != "g" || *it.Kcal != 375 || it.NutritionProvenance != "user" || it.FoodID == nil {
		t.Fatalf("%+v", it)
	}
}

func TestConfirmSavesAWeightlessMyFoodByServing(t *testing.T) {
	h := testHandler(t)
	id := addMyFood(t, h, "Test loose", nil, gramsPtr(150), true)
	rv := newReview(t, h)
	item := `{"food_ref":"hf:` + id64(id) + `","unit":"serving","servings":1.5,"idx":0,"name":"Test loose","grams":0,"kcal":225}`
	if w := cameraConfirmDo(h, myFoodConfirm(h, rv.Nonce, item), nil); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	it := liveItems(t, h)[0]
	if it.Unit != "serving" || it.Amount != 1.5 || it.Grams != nil || *it.Kcal != 225 || it.QuantityProvenance != "user_confirmed" || it.NutritionProvenance != "user" {
		t.Fatalf("%+v", it)
	}
	if it.AIEstGrams == nil || *it.AIEstGrams != 150 {
		t.Fatalf("the AI's grams stay with the row: %+v", it.AIEstGrams)
	}
}

func TestConfirmRefusesStaleOrForgedMyFoodRows(t *testing.T) {
	h := testHandler(t)
	weighted := addMyFood(t, h, "Test powder", gramsPtr(40), gramsPtr(100), true)
	loose := addMyFood(t, h, "Test loose", nil, gramsPtr(150), true)
	off := addMyFood(t, h, "Test off", gramsPtr(40), gramsPtr(100), false)
	rv := newReview(t, h) // a refused confirm leaves the nonce fresh
	refuse := func(name, item string) {
		t.Helper()
		if w := cameraConfirmDo(h, myFoodConfirm(h, rv.Nonce, item), nil); w.Code != 400 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
		if diaryCount(t, h) != 0 {
			t.Fatalf("%s wrote rows", name)
		}
	}
	refuse("forged macros", `{"food_ref":"hf:`+id64(weighted)+`","idx":0,"name":"x","grams":150,"kcal":100}`)
	refuse("inactive", `{"food_ref":"hf:`+id64(off)+`","idx":0,"name":"x","grams":150,"kcal":375}`)
	refuse("deleted", `{"food_ref":"hf:9999","idx":0,"name":"x","grams":150}`)
	refuse("serving with no hf ref", `{"unit":"serving","servings":1,"idx":0,"name":"x","grams":0}`)
	refuse("serving for a weighted food", `{"food_ref":"hf:`+id64(weighted)+`","unit":"serving","servings":1,"idx":0,"name":"x","grams":0}`)
	refuse("grams for a weightless food", `{"food_ref":"hf:`+id64(loose)+`","idx":0,"name":"x","grams":150,"kcal":225}`)
	refuse("servings zero", `{"food_ref":"hf:`+id64(loose)+`","unit":"serving","servings":0.004,"idx":0,"name":"x","grams":0}`)
	refuse("forged serving macros", `{"food_ref":"hf:`+id64(loose)+`","unit":"serving","servings":1,"idx":0,"name":"x","grams":0,"kcal":1}`)
	refuse("unknown unit", `{"unit":"cup","idx":0,"name":"x","grams":10}`)
	// The weight is cleared after the review showed grams: the grams row is stale.
	f, _ := h.Service.Repo.GetHealthFood(weighted)
	f.ServingGrams = nil
	if err := h.Service.Repo.UpdateHealthFood(f); err != nil {
		t.Fatal(err)
	}
	if w := cameraConfirmDo(h, myFoodConfirm(h, rv.Nonce, `{"food_ref":"hf:`+id64(weighted)+`","idx":0,"name":"x","grams":150,"kcal":375}`), nil); w.Code != 400 || !strings.Contains(w.Body.String(), "Pick it again with Swap") {
		t.Fatalf("weight cleared: %d %s", w.Code, w.Body.String())
	}
}

// Two My foods and a database item are one meal: all or nothing, and a replay
// writes nothing more (GYST-181 c3).
func TestConfirmTwoMyFoodsIsOneMealAndReplayWritesNothing(t *testing.T) {
	h := testHandler(t)
	a := addMyFood(t, h, "Test powder", gramsPtr(40), gramsPtr(100), true)
	b := addMyFood(t, h, "Test loose", nil, gramsPtr(150), true)
	seedDatabaseFood(t, h, "usda_fdc", "1", "Test rice", 130)
	rv := newReview(t, h)
	body := myFoodConfirm(h, rv.Nonce, `{"food_ref":"hf:`+id64(a)+`","idx":0,"name":"Test powder","grams":40,"kcal":100},`+
		`{"food_ref":"hf:`+id64(b)+`","unit":"serving","servings":1,"name":"Test loose","grams":0,"kcal":150},`+
		`{"name":"By hand","grams":10}`)
	if w := cameraConfirmDo(h, body, nil); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if diaryCount(t, h) != 3 {
		t.Fatalf("items: %d", diaryCount(t, h))
	}
	linked := 0
	for _, it := range liveItems(t, h) {
		if it.FoodID != nil {
			linked++
			if f, err := h.Service.Repo.GetNutritionFood(*it.FoodID); err != nil || f.Version != 1 || f.Provider != "user" {
				t.Fatalf("mirror: %+v %v", f, err)
			}
		}
	}
	if linked != 2 {
		t.Fatalf("items linked to a mirror: %d", linked)
	}
	if w := cameraConfirmDo(h, body, nil); w.Code != 200 || diaryCount(t, h) != 3 {
		t.Fatalf("replay: %d items %d", w.Code, diaryCount(t, h))
	}
}

// c4: a later weight change leaves the logged meal alone.
func TestChangingTheWeightLaterLeavesLoggedMealsAlone(t *testing.T) {
	h := testHandler(t)
	id := addMyFood(t, h, "Test loose", nil, gramsPtr(150), true)
	rv := newReview(t, h)
	item := `{"food_ref":"hf:` + id64(id) + `","unit":"serving","servings":2,"idx":0,"name":"Test loose","grams":0,"kcal":300}`
	if w := cameraConfirmDo(h, myFoodConfirm(h, rv.Nonce, item), nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	before := liveItems(t, h)[0]
	f, _ := h.Service.Repo.GetHealthFood(id)
	f.ServingGrams = gramsPtr(30)
	if err := h.Service.Repo.UpdateHealthFood(f); err != nil {
		t.Fatal(err)
	}
	after := liveItems(t, h)[0]
	if after.Unit != "serving" || after.Amount != 2 || after.Grams != nil || *after.Kcal != *before.Kcal || *after.FoodVersion != *before.FoodVersion {
		t.Fatalf("before %+v after %+v", before, after)
	}
}
