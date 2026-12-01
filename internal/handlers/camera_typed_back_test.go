package handlers

import (
	"encoding/json"
	"math"
	"os/exec"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/healthcoach"
)

// GYST-180 TR1: an AI number typed back unchanged keeps its AI label when the
// grams change afterwards. Runs the real food-camera.js on a small DOM
// (testdata/food_camera_typed_back.cjs), posts what it posted through the real
// confirm route and reads the stored row. Fails when node is not installed: a
// skipped check would pass a wrong fix.
func TestCameraTypedBackAINumberKeepsItsLabel(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_typed_back.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]struct {
		Item    map[string]any `json:"item"`
		AIShare any            `json:"aiShare"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	e22 := healthcoach.FoodEstimate{Kcal: 22, ProteinG: 2, CarbsG: 3, FatG: 1}
	e100 := healthcoach.FoodEstimate{Kcal: 100, ProteinG: 10, CarbsG: 12, FatG: 4}
	e14 := healthcoach.FoodEstimate{Kcal: 14, ProteinG: 2, CarbsG: 3, FatG: 1}
	// the AI's numbers and grams, posted kcal and grams, labelled after the server save
	cases := []struct {
		name     string
		est      healthcoach.FoodEstimate
		estG     float64
		kcal     float64
		labelled bool
		grams    float64
	}{
		{"a", e22, 50, 46.0, true, 104.44},
		{"a_comma", e22, 50, 46.0, true, 104.44},
		{"b", e100, 300, 100, true, 300},
		{"b_step", e100, 300, 36.7, true, 110},
		{"c_stop", e14, 100, 28, true, 200},
		{"c_retype", e14, 100, 28, true, 200},
		{"c_through", e14, 100, 2810, false, 200},
		{"c_owner", e14, 100, 60, false, 200},
	}
	for _, c := range cases {
		g, ok := got[c.name]
		if !ok || g.Item == nil {
			t.Fatalf("%s: no result", c.name)
		}
		gr, _ := g.Item["grams"].(float64)
		kc, _ := g.Item["kcal"].(float64)
		if gr != c.grams || math.Abs(kc-c.kcal) > 1e-9 {
			t.Errorf("%s: posted %v kcal at %v g, want %v at %v", c.name, kc, gr, c.kcal, c.grams)
		}
		// The label after the save is read from the row the real confirm route
		// stored, not from the posted numbers.
		stored := confirmStored(t, c.name, c.estG, c.est, scriptPost{Item: g.Item, Portion: 1})
		if held := stored.Estimated().Kcal; held != c.labelled {
			t.Errorf("%s: stored kcal %v labelled as the AI's = %v, want %v", c.name, stored.Kcal, held, c.labelled)
		}
		if // The meal total counts the kcal as the AI's only while it is (the
		// other three values stay the AI's here, so the share is a number or null).
		(g.AIShare != nil) != c.labelled {
			t.Errorf("%s: review counts the kcal as AI = %v, want %v", c.name, g.AIShare != nil, c.labelled)
		}
	}
}
