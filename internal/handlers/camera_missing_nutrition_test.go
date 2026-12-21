package handlers

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-304: runs the real food-camera.js on the scenarios of
// testdata/food_camera_missing_scenarios.json. A missing node FAILS (as in
// camera_typed_back_wide_test.go): a skipped check would let a wrong fix through.

type missingRun struct {
	Item  map[string]any `json:"item"`
	Tags  []string       `json:"tags"`
	After struct {
		Error string `json:"error"`
		Rows  int    `json:"rows"`
		Grams string `json:"grams"`
	} `json:"after"`
}

func runMissing(t *testing.T) map[string]missingRun {
	t.Helper()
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
	var got map[string]missingRun
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	return got
}

// c4: a food with no AI estimate says plainly that nutrition is missing and the
// save posts null for all four values, never 0.
func TestCameraReviewSaysNutritionMissingAndPostsNull(t *testing.T) {
	r := runMissing(t)["no_estimate"]
	if !strings.Contains(strings.Join(r.Tags, "|"), "Nutrition missing: type it or Swap") {
		t.Fatalf("tags %q lack the missing-nutrition line", r.Tags)
	}
	for _, k := range []string{"kcal", "protein_g", "carbs_g", "fat_g"} {
		if v, present := r.Item[k]; !present || v != nil {
			t.Errorf("posted %s = %v, want null (never 0)", k, v)
		}
	}
}

// A refused repeat is never a bare error: the review stays on screen (no
// reload; the row and the typed grams kept) with the server's plain message.
func TestCameraRefusedRepeatKeepsTheReviewAndEdits(t *testing.T) {
	r := runMissing(t)["refused_twice"]
	if r.After.Rows != 1 || r.After.Grams != "250" {
		t.Fatalf("review lost its rows or edits after a refused save: %+v", r.After)
	}
	for _, want := range []string{"Test food is listed twice", "Change the grams of one, or remove one", "Nothing was saved"} {
		if !strings.Contains(r.After.Error, want) {
			t.Errorf("message %q lacks %q", r.After.Error, want)
		}
	}
}
