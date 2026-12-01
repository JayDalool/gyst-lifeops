package handlers

import (
	"encoding/json"
	"math"
	"os/exec"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-180 TR1: an AI number typed back unchanged keeps its AI label when the
// grams change afterwards. Runs the real food-camera.js on a small DOM
// (testdata/food_camera_typed_back.cjs); skipped when node is not installed.
func TestCameraTypedBackAINumberKeepsItsLabel(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not installed: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_typed_back.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]struct {
		Item struct {
			Grams float64 `json:"grams"`
			Kcal  float64 `json:"kcal"`
		} `json:"item"`
		AIShare any `json:"aiShare"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	// estimate kcal, estimate grams, posted kcal, labelled after the server save
	cases := []struct {
		name      string
		est, estG float64
		kcal      float64
		labelled  bool
		grams     float64
	}{
		{"a", 22, 50, 46.0, true, 104.44},
		{"a_comma", 22, 50, 46.0, true, 104.44},
		{"b", 100, 300, 100, true, 300},
		{"b_step", 100, 300, 36.7, true, 110},
		{"c_stop", 14, 100, 28, true, 200},
		{"c_retype", 14, 100, 28, true, 200},
		{"c_through", 14, 100, 2810, false, 200},
		{"c_owner", 14, 100, 60, false, 200},
	}
	for _, c := range cases {
		g, ok := got[c.name]
		if !ok {
			t.Fatalf("%s: no result", c.name)
		}
		if g.Item.Grams != c.grams || math.Abs(g.Item.Kcal-c.kcal) > 1e-9 {
			t.Errorf("%s: posted %v kcal at %v g, want %v at %v", c.name, g.Item.Kcal, g.Item.Grams, c.kcal, c.grams)
		}
		// The server's rule for "still the AI's number" on what was posted.
		if held := models.EstimateHolds(&g.Item.Kcal, &c.est, g.Item.Grams, c.estG); held != c.labelled {
			t.Errorf("%s: label after save %v, want %v", c.name, held, c.labelled)
		}
		if // The meal total counts the kcal as the AI's only while it is (the
		// other three values stay the AI's here, so the share is a number or null).
		(g.AIShare != nil) != c.labelled {
			t.Errorf("%s: review counts the kcal as AI = %v, want %v", c.name, g.AIShare != nil, c.labelled)
		}
	}
}
