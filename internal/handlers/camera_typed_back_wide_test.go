package handlers

import (
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
)

// GYST-180 step 2 (reviews of GYST-195: B2 skip proof, B3 blank grams, TR1
// restore). Runs the real food-camera.js on a small DOM for every scenario of
// testdata/food_camera_scenarios.json (fictional numbers), then posts what the
// script posted through the real confirm route and reads the stored row. A
// missing node FAILS the tests (as camera_ai_rounding_test.go does): a skipped
// check would have let a wrong fix through.

type scenarioWant struct {
	Grams float64 `json:"grams"`
	// null in the file: the owner cleared the field, so NULL is posted and stored, never 0.
	Kcal     *float64 `json:"kcal"`
	ProteinG *float64 `json:"protein_g"`
	CarbsG   *float64 `json:"carbs_g"`
	FatG     *float64 `json:"fat_g"`
	Label    []bool   `json:"label"` // kcal, protein, carbs, fat: still the AI's after the save
	Portion  float64  `json:"portion"`
}

type scenario struct {
	ID   string                   `json:"id"`
	Note string                   `json:"note"`
	Eg   float64                  `json:"eg"`
	Est  healthcoach.FoodEstimate `json:"est"`
	Want scenarioWant             `json:"want"`
}

type scriptPost struct {
	Item    map[string]any `json:"item"`
	Portion float64        `json:"portion"`
}

func runScenarios(t *testing.T) ([]scenario, map[string]scriptPost) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_scenarios.cjs"))
	file, _ := filepath.Abs(filepath.Join("testdata", "food_camera_scenarios.json"))
	raw, err := exec.Command(node, script, root, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]*scriptPost
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var list []scenario
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]scriptPost{}
	for _, s := range list {
		p, ok := got[s.ID]
		if !ok || p == nil {
			t.Fatalf("%s: the review refused to post or gave no result", s.ID)
		}
		out[s.ID] = *p
	}
	return list, out
}

func postedNum(t *testing.T, id string, item map[string]any, k string) float64 {
	t.Helper()
	v, ok := item[k].(float64)
	if !ok {
		t.Fatalf("%s: posted %s = %v, want a number", id, k, item[k])
	}
	return v
}

// confirmStored sends the script's posted item through the real confirm route
// for a photo whose unmatched food has the AI's numbers, and returns the row
// the server stored (so a label is read from the stored values, not guessed).
func confirmStored(t *testing.T, id string, estG float64, est healthcoach.FoodEstimate, p scriptPost) models.DiaryItem {
	t.Helper()
	h := testHandler(t)
	e := est
	rv := cameraAnalyze(t, h, healthcoach.FoodPhotoResult{Items: []healthcoach.FoodPhotoItem{
		{Name: "Test food", Role: "main", EstGrams: &estG, Confidence: 0.9, Visible: true, Est: &e}},
		Uncertainties: []string{}, Questions: []string{}})
	if n := h.camera.m[rv.Nonce]; len(n.estNut) != 1 || n.estNut[0] == nil {
		t.Fatalf("%s: the review carries no estimate for the food", id)
	}
	b, _ := json.Marshal(map[string]any{"nonce": rv.Nonce, "slot": "dinner", "portion": p.Portion, "items": []map[string]any{p.Item}})
	if w := cameraConfirmDo(h, string(b), nil); w.Code != 200 {
		t.Fatalf("%s: confirm %d: %s", id, w.Code, w.Body.String())
	}
	items, err := h.Service.ListDiaryItems(h.Service.TodayString())
	if err != nil || len(items) != 1 {
		t.Fatalf("%s: stored %d items, %v", id, len(items), err)
	}
	return items[0]
}

func TestCameraScenariosPostAndLabelThroughConfirm(t *testing.T) {
	list, got := runScenarios(t)
	for _, s := range list {
		p := got[s.ID]
		w := s.Want
		if g := postedNum(t, s.ID, p.Item, "grams"); g != w.Grams {
			t.Errorf("%s (%s): posted %v g, want %v", s.ID, s.Note, g, w.Grams)
		}
		if math.Abs(p.Portion-w.Portion) > 1e-9 {
			t.Errorf("%s: portion %v, want %v", s.ID, p.Portion, w.Portion)
		}
		for k, want := range map[string]*float64{"kcal": w.Kcal, "protein_g": w.ProteinG, "carbs_g": w.CarbsG, "fat_g": w.FatG} {
			if want == nil {
				if v, ok := p.Item[k]; !ok || v != nil {
					t.Errorf("%s (%s): posted %s = %v, want null", s.ID, s.Note, k, v)
				}
				continue
			}
			if v := postedNum(t, s.ID, p.Item, k); math.Abs(v-*want) > 1e-9 {
				t.Errorf("%s (%s): posted %s = %v, want %v", s.ID, s.Note, k, v, *want)
			}
		}
		it := confirmStored(t, s.ID, s.Eg, s.Est, p)
		for _, c := range []struct {
			name         string
			want, stored *float64
		}{{"kcal", w.Kcal, it.Kcal}, {"protein_g", w.ProteinG, it.ProteinG}, {"carbs_g", w.CarbsG, it.CarbsG}, {"fat_g", w.FatG, it.FatG}} {
			if (c.want == nil) != (c.stored == nil) {
				t.Errorf("%s (%s): stored %s NULL = %v, want %v", s.ID, s.Note, c.name, c.stored == nil, c.want == nil)
			}
		}
		lab := it.Estimated()
		have := []bool{lab.Kcal, lab.ProteinG, lab.CarbsG, lab.FatG}
		for i, name := range []string{"kcal", "protein_g", "carbs_g", "fat_g"} {
			if have[i] != w.Label[i] {
				t.Errorf("%s (%s): stored %s labelled as the AI's = %v, want %v", s.ID, s.Note, name, have[i], w.Label[i])
			}
		}
	}
}
