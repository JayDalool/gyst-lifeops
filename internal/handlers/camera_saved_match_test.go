package handlers

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-241 c3 (GYST-236 B4): the review script reads the server's per-value
// flags for a matched food. The real food-camera.js runs on a small DOM
// (testdata/food_camera_saved_match.cjs). Fails when node is not installed: a
// skipped check would pass a script that treats a saved AI food as measured.
// Red without the match branch of aiField: tag, meal total and speech would
// all call the AI's numbers measured.
func TestReviewScriptLabelsSavedAIFoodPerValue(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_saved_match.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]struct {
		Tags    []string       `json:"tags"`
		Total   string         `json:"total"`
		Live    string         `json:"live"`
		AIShare any            `json:"aiShare"`
		Posted  map[string]any `json:"posted"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	t.Run("TestCameraReviewPartialTagNamesAlreadyEstimatedNutrients", func(t *testing.T) {
		if tags := got["unmatchedPartial"].Tags; len(tags) != 1 || tags[0] != "Nutrition: AI estimate for protein; other values are yours" {
			t.Fatalf("partial review tags: %q", tags)
		}
	})
	t.Run("TestCameraReviewOwnerEditedNutritionTagOmitsAIHistory", func(t *testing.T) {
		if tags := got["unmatchedOwner"].Tags; len(tags) != 1 || tags[0] != "Nutrition: yours" {
			t.Fatalf("owner review tags: %q", tags)
		}
		if tags := got["unmatchedFull"].Tags; len(tags) != 1 || tags[0] != "Nutrition: AI estimate" {
			t.Fatalf("full AI review tags: %q", tags)
		}
	})
	t.Run("TestCameraMealSummaryNamesMealScope", func(t *testing.T) {
		if total := got["unmatchedFull"].Total; !strings.Contains(total, "Meal includes AI estimates: 1 item, about 200 kcal") {
			t.Fatalf("meal total: %q", total)
		}
	})
	words := func(s string) bool { return strings.Contains(strings.ToLower(s), "ai estimate") }
	for _, name := range []string{"allAI", "partAI", "swapToAI"} {
		g := got[name]
		if len(g.Tags) != 1 || !strings.Contains(g.Tags[0], "My foods, AI estimate") {
			t.Errorf("%s: tag %v", name, g.Tags)
		}
		if !strings.Contains(g.Total, "Meal includes AI estimates") {
			t.Errorf("%s: meal total %q does not say it includes AI estimates", name, g.Total)
		}
	}
	// Every value AI: kcal is counted as estimated and spoken as such.
	if a := got["allAI"]; a.AIShare != 300.0 || !strings.Contains(a.Total, "about 300 kcal") || !strings.HasSuffix(a.Live, ", AI estimate") {
		t.Errorf("allAI: %+v", a)
	}
	// Only protein AI: the item counts, but its kcal is not called an estimate
	// (no "about", nothing spoken), and the tag names the AI value.
	if p := got["partAI"]; p.AIShare != nil || strings.Contains(p.Total, "about") || words(p.Live) || !strings.Contains(p.Tags[0], "(AI: protein)") {
		t.Errorf("partAI: %+v", p)
	}
	if s := got["swapToAI"]; !strings.Contains(s.Live, "AI estimate") {
		t.Errorf("swapToAI: nothing said about the AI food: %q", s.Live)
	}
	// The owner's own food and the database never carry an AI word.
	for _, name := range []string{"ownerSaved", "database", "swapToOwn"} {
		g := got[name]
		if words(strings.Join(g.Tags, " ")) || words(g.Total) || words(g.Live) || g.AIShare != "none" {
			t.Errorf("%s carries AI words: %+v", name, g)
		}
	}
	if !strings.Contains(got["ownerSaved"].Tags[0], "My foods") || !strings.Contains(got["swapToOwn"].Tags[0], "My foods") {
		t.Error("the source of an owner-typed food is not named")
	}
	// Swapping keeps the posted values the food's own, with its ref.
	if s := got["swapToAI"].Posted; s["food_ref"] != "nf:2" || s["kcal"] != 200.0 {
		t.Errorf("swapToAI posted %v", s)
	}
}
