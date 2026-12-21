package handlers

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-304 c4: runs the real food-camera.js on a food the AI gave no estimate
// for. The review says plainly that nutrition is missing and what to do, and
// the save posts null for all four values, never 0. A missing node FAILS (as in
// camera_typed_back_wide_test.go): a skipped check would let a wrong fix through.
func TestCameraReviewSaysNutritionMissingAndPostsNull(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_scenarios.cjs"))
	file, _ := filepath.Abs(filepath.Join("testdata", "food_camera_missing_scenarios.json"))
	raw, err := exec.Command(node, script, root, file).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]struct {
		Item map[string]any `json:"item"`
		Tags []string       `json:"tags"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	r, ok := got["no_estimate"]
	if !ok {
		t.Fatal("the review refused to post")
	}
	if !strings.Contains(strings.Join(r.Tags, "|"), "Nutrition missing: type it or Swap") {
		t.Fatalf("tags %q lack the missing-nutrition line", r.Tags)
	}
	for _, k := range []string{"kcal", "protein_g", "carbs_g", "fat_g"} {
		if v, present := r.Item[k]; !present || v != nil {
			t.Errorf("posted %s = %v, want null (never 0)", k, v)
		}
	}
}
