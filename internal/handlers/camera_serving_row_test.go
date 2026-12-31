package handlers

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

// GYST-181 c3: a My food with no weight is offered by the serving. Runs the real
// food-camera.js on a small DOM (testdata/food_camera_serving.cjs), then posts
// what it posted through the real confirm route. Fails when node is missing: a
// skipped check would pass a wrong script. Fictional values only.
func TestCameraServingRowInTheReviewScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	h := testHandler(t)
	loose := addMyFood(t, h, "Test loose", nil, gramsPtr(150), true)
	weighted := addMyFood(t, h, "Test powder", gramsPtr(40), gramsPtr(100), true)
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_serving.cjs"))
	raw, err := exec.Command(node, script, root, "hf:"+id64(loose), "hf:"+id64(weighted)).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got struct {
		Swapped struct {
			Value       string  `json:"value"`
			Label       bool    `json:"label"`
			GramsLabel  bool    `json:"gramsLabel"`
			ZeroG       bool    `json:"zeroG"`
			Note        bool    `json:"note"`
			KcalIsInput bool    `json:"kcalIsInput"`
			Kcal        float64 `json:"kcal"`
			Tags        bool    `json:"tags"`
		} `json:"swapped"`
		X15 struct {
			Value string  `json:"value"`
			Kcal  float64 `json:"kcal"`
		} `json:"x15"`
		X1    struct{ Value string } `json:"x1"`
		Typed struct{ Kcal float64 } `json:"typed"`
		Back  struct{ Value string } `json:"typedBack"`
		Post  map[string]any         `json:"posted"`
		Swap  struct {
			Value      string  `json:"value"`
			GramsLabel bool    `json:"gramsLabel"`
			Kcal       float64 `json:"kcal"`
		} `json:"back"`
		Again    struct{ Value string } `json:"again"`
		Rounding []struct {
			Per   float64 `json:"per"`
			S     float64 `json:"s"`
			Shown string  `json:"shown"`
		} `json:"rounding"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	s := got.Swapped
	if s.Value != "1" || !s.Label || s.GramsLabel || s.ZeroG || !s.Note || s.KcalIsInput || s.Kcal != 150 || !s.Tags {
		t.Errorf("serving row after Swap: %+v", s)
	}
	if got.X15.Value != "1.5" || got.X15.Kcal != 225 {
		t.Errorf("x1.5: %+v", got.X15)
	}
	if got.X1.Value != "1" {
		t.Errorf("x1 must restore 1: %+v", got.X1)
	}
	// 2 servings shown at x1.5 is a base of 1.33 servings; its kcal at x1.5 is 2 x 150.
	if got.Typed.Kcal != 300 || got.Back.Value != "1.33" {
		t.Errorf("typed 2 at x1.5: %+v %+v", got.Typed, got.Back)
	}
	if got.Swap.Value != "150" || !got.Swap.GramsLabel || got.Swap.Kcal != 375 {
		t.Errorf("swap back to a gram food: %+v", got.Swap)
	}
	if got.Again.Value != "1" {
		t.Errorf("a serving food starts at 1 serving: %q", got.Again.Value)
	}
	if got.Post["unit"] != "serving" || got.Post["servings"] != 1.5 || got.Post["grams"] != nil || got.Post["food_ref"] != "hf:"+id64(loose) {
		t.Fatalf("posted: %v", got.Post)
	}
	// The same JSON goes through the real route and is stored as a serving row.
	rv := newReview(t, h)
	item, _ := json.Marshal(got.Post)
	if w := cameraConfirmDo(h, myFoodConfirm(h, rv.Nonce, string(item)), nil); w.Code != 200 {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	it := liveItems(t, h)[0]
	if it.Unit != "serving" || it.Amount != 1.5 || it.Grams != nil || *it.Kcal != 225 {
		t.Fatalf("stored %+v", it)
	}
	// The script's serving rounding is the server's (CameraScale to 0.1).
	for _, r := range got.Rounding {
		per := r.Per
		n := services.RoundNutrients(services.CameraScale(models.Nutrients{Kcal: &per}, r.S, 1))
		if want := strconv.FormatFloat(*n.Kcal, 'f', -1, 64); r.Shown != want {
			t.Errorf("%v x %v: script %s, server %s", r.Per, r.S, r.Shown, want)
		}
	}
}
