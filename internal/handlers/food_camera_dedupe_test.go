package handlers

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
)

// GYST-304: one photo of a mixed plate must not save the same food twice or a
// dish together with its own parts. Made-up names and numbers only; the model is
// the in-process fake, so a real photo stays unproven.

func fpi(name string, grams float64, est *healthcoach.FoodEstimate) healthcoach.FoodPhotoItem {
	return healthcoach.FoodPhotoItem{Name: name, Role: "main", EstGrams: gramsPtr(grams), Confidence: 0.9, Visible: true, Est: est}
}

func estOf(kcal float64) *healthcoach.FoodEstimate {
	return &healthcoach.FoodEstimate{Kcal: kcal, ProteinG: kcal / 20, CarbsG: kcal / 10, FatG: kcal / 40}
}

func plate(items ...healthcoach.FoodPhotoItem) healthcoach.FoodPhotoResult {
	return healthcoach.FoodPhotoResult{Items: items, Uncertainties: []string{}, Questions: []string{}}
}

func names(rv photoReview) []string {
	var out []string
	for _, it := range rv.Items {
		out = append(out, it.Name)
	}
	return out
}

func idxs(rv photoReview) []int {
	var out []int
	for _, it := range rv.Items {
		out = append(out, it.Idx)
	}
	return out
}

func TestMergePhotoItemsRules(t *testing.T) {
	mk := func(ns ...string) []healthcoach.FoodPhotoItem {
		var out []healthcoach.FoodPhotoItem
		for _, n := range ns {
			out = append(out, fpi(n, 100, nil))
		}
		return out
	}
	for _, c := range []struct {
		name  string
		items []string
		keep  []int
		notes int
	}{
		{"all different", []string{"test rice", "test salad"}, []int{0, 1}, 0},
		{"same food twice, spacing and case", []string{"Test rice", " test  RICE ", "test salad"}, []int{0, 2}, 1},
		{"dish and two parts", []string{"curry with rice", "curry", "rice", "salad"}, []int{1, 2, 3}, 1},
		{"dish and one part keeps the dish", []string{"curry with rice", "curry", "rice cake"}, []int{0, 2}, 1},
		{"shared word is not a part", []string{"curry with rice", "rice cake"}, []int{0, 1}, 0},
		{"joiner dish with no part listed", []string{"test mac and cheese"}, []int{0}, 0},
		{"and joiner", []string{"bread and butter", "bread", "butter"}, []int{1, 2}, 1},
		{"dish next to a repeated part", []string{"curry with rice", "rice"}, []int{0}, 1},
		{"dish next to a part listed twice", []string{"curry with rice", "rice", "Rice "}, []int{0}, 2},
		{"part repeated inside the dish name", []string{"curry with rice and rice", "rice"}, []int{0}, 1},
		{"a dish is not its own part", []string{"rice with rice"}, []int{0}, 0},
	} {
		keep, notes := mergePhotoItems(mk(c.items...))
		if !reflect.DeepEqual(keep, c.keep) || len(notes) != c.notes {
			t.Errorf("%s: keep %v notes %q, want keep %v and %d notes", c.name, keep, notes, c.keep, c.notes)
		}
	}
}

// c1: three distinct foods save as three entries, and the note names the dish.
func TestMixedPlateSavesThreeEntries(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, plate(
		fpi("curry with rice", 350, estOf(700)), fpi("curry", 200, estOf(400)),
		fpi("rice", 150, estOf(200)), fpi("salad", 100, estOf(60))))
	if got := names(rv); !reflect.DeepEqual(got, []string{"curry", "rice", "salad"}) {
		t.Fatalf("review items %v", got)
	}
	if !strings.Contains(strings.Join(rv.Uncertainties, "|"), "curry with rice was left out") {
		t.Fatalf("no note for the dropped dish: %q", rv.Uncertainties)
	}
	rows := []map[string]any{}
	for _, it := range rv.Items {
		rows = append(rows, map[string]any{"idx": it.Idx, "name": it.Name, "grams": *it.EstGrams})
	}
	b, _ := json.Marshal(map[string]any{"nonce": rv.Nonce, "slot": "dinner", "items": rows})
	if w := cameraConfirmDo(h, string(b), nil); w.Code != http.StatusOK {
		t.Fatalf("confirm %d: %s", w.Code, w.Body.String())
	}
	if n := diaryCount(t, h); n != 3 {
		t.Fatalf("saved %d entries, want 3", n)
	}
}

// Addendum (a): a shared word never counts; the one listed part is dropped.
func TestSharedWordDoesNotDropAndOnePartIsDropped(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, plate(fpi("curry with rice", 350, estOf(700)), fpi("curry", 200, estOf(400)), fpi("rice cake", 40, estOf(150))))
	if got := names(rv); !reflect.DeepEqual(got, []string{"curry with rice", "rice cake"}) {
		t.Fatalf("review items %v", got)
	}
	if !strings.Contains(strings.Join(rv.Uncertainties, "|"), "curry was left out because it is already part of curry with rice") {
		t.Fatalf("note %q", rv.Uncertainties)
	}
}

// A dish with none of its parts listed stays one entry with its own estimate.
func TestJoinerDishAloneKeepsItsEstimate(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, plate(fpi("test mac and cheese", 250, estOf(500))))
	if len(rv.Items) != 1 || rv.Items[0].Est == nil || rv.Items[0].Est.Kcal != 500 || len(rv.Uncertainties) != 0 {
		t.Fatalf("%+v %q", rv.Items, rv.Uncertainties)
	}
}

// Addendum (b): items 1 and 2 keep idx 1 and 2 and each saves its own estimate.
func TestKeptRowsKeepTheirOwnEstimate(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, plate(fpi("curry with rice", 350, estOf(700)), fpi("curry", 200, estOf(400)), fpi("rice", 150, estOf(200))))
	if got := idxs(rv); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("idx %v", got)
	}
	b, _ := json.Marshal(map[string]any{"nonce": rv.Nonce, "slot": "dinner", "items": []map[string]any{
		{"idx": 1, "name": "curry", "grams": 200, "kcal": 400, "protein_g": 20, "carbs_g": 40, "fat_g": 10},
		{"idx": 2, "name": "rice", "grams": 150, "kcal": 200, "protein_g": 10, "carbs_g": 20, "fat_g": 5}}})
	if w := cameraConfirmDo(h, string(b), nil); w.Code != http.StatusOK {
		t.Fatalf("confirm %d: %s", w.Code, w.Body.String())
	}
	items, _ := h.Service.ListDiaryItems(h.Service.TodayString())
	want := map[string]float64{"curry": 400, "rice": 200}
	if len(items) != 2 {
		t.Fatalf("%d items", len(items))
	}
	for _, it := range items {
		if it.AIEstKcal == nil || *it.AIEstKcal != want[strings.ToLower(it.Name)] {
			t.Errorf("%s stored ai_est kcal %v, want %v", it.Name, it.AIEstKcal, want[strings.ToLower(it.Name)])
		}
	}
}

// Addendum (c): a hand-added row and an earlier saved row of the same name are
// never refused or removed; only photo rows (with idx) are compared.
func TestHandAddedAndSavedRowsAreNeverRefused(t *testing.T) {
	h := testHandler(t)
	// The photo route is rate limited, so the earlier meal gets a nonce directly.
	nonce := h.camera.issueWithNutrition("", []*float64{gramsPtr(150)}, []*models.Nutrients{nil}, h.Service.Now())
	b, _ := json.Marshal(map[string]any{"nonce": nonce, "slot": "lunch", "items": []map[string]any{{"idx": 0, "name": "test rice", "grams": 150}}})
	if w := cameraConfirmDo(h, string(b), nil); w.Code != http.StatusOK {
		t.Fatalf("first confirm %d: %s", w.Code, w.Body.String())
	}
	before, _ := h.Service.ListDiaryItems(h.Service.TodayString())
	rv := cameraAnalyze(t, h, plate(fpi("test rice", 150, estOf(200))))
	b, _ = json.Marshal(map[string]any{"nonce": rv.Nonce, "slot": "dinner", "items": []map[string]any{
		{"idx": 0, "name": "test rice", "grams": 150}, {"name": "Test Rice", "grams": 80, "kcal": 100}}})
	if w := cameraConfirmDo(h, string(b), nil); w.Code != http.StatusOK {
		t.Fatalf("second confirm %d: %s", w.Code, w.Body.String())
	}
	after, _ := h.Service.ListDiaryItems(h.Service.TodayString())
	if len(before) != 1 || len(after) != 3 {
		t.Fatalf("diary rows before %d after %d, want 1 and 3", len(before), len(after))
	}
	var old *models.DiaryItem
	for i := range after {
		if after[i].ID == before[0].ID {
			old = &after[i]
		}
	}
	if old == nil || old.Name != before[0].Name || old.Grams == nil || before[0].Grams == nil || *old.Grams != *before[0].Grams {
		t.Fatalf("the earlier row changed: %+v vs %+v", old, before[0])
	}
}

// c2: the same food twice is one review item with the first one's grams.
func TestSameFoodTwiceIsOneItemWithFirstGrams(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, plate(fpi("Test rice", 120, estOf(160)), fpi(" test  RICE ", 80, estOf(110))))
	if len(rv.Items) != 1 || *rv.Items[0].EstGrams != 120 {
		t.Fatalf("%+v", rv.Items)
	}
	if !strings.Contains(strings.Join(rv.Uncertainties, "|"), "listed twice; kept once") {
		t.Fatalf("note %q", rv.Uncertainties)
	}
}

// c2: confirm refuses two photo rows of one food and saves nothing.
func TestConfirmRefusesTwoPhotoRowsOfOneFood(t *testing.T) {
	h := testHandler(t)
	rv := cameraAnalyze(t, h, plate(fpi("test rice", 100, estOf(130)), fpi("test salad", 100, estOf(60))))
	b, _ := json.Marshal(map[string]any{"nonce": rv.Nonce, "slot": "dinner", "items": []map[string]any{
		{"idx": 0, "name": "Test rice", "grams": 100}, {"idx": 1, "name": " test  RICE", "grams": 100}}})
	w := cameraConfirmDo(h, string(b), nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "is listed twice. Change the grams of one, or remove one. Nothing was saved.") {
		t.Fatalf("%d: %s", w.Code, w.Body.String())
	}
	if n := diaryCount(t, h); n != 0 {
		t.Fatalf("a refused confirm saved %d entries", n)
	}
}
