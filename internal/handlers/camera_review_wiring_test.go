package handlers

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// GYST-192 c3: four behaviours of the photo review screen were guarded by no
// test, so undoing any of them left every Go test green (probe on ebacb61: 7 of
// 8 mutants of food-camera.js survived). The real script runs on a fake page
// (testdata/food_camera_wiring.cjs) and Go asserts the exact text it produced.
// Fails, not skips, when node is missing, like the sibling camera tests.
// Red when: a nutrient keystroke is rewritten (typing_*), the ratio is not
// captured before grams move (capture_*), a stale /photo/foods answer is used
// or not invalidated on typing or reopening (stale_*), or the spoken line stops
// naming the AI estimate (speech_*).
func TestReviewScriptWiring(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_wiring.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	want := map[string]string{
		// Typing appends to what the field holds; the script must not rewrite it.
		"typing_owner": `["0","0.","0.0","0.05"]`,
		"typing_ai":    `["0","02","020","0200","0200.","0200.0"]`,
		// Nutrients typed before grams keep their ratio when grams step or the slider moves.
		"capture_step":   `"55"`,
		"capture_slider": `"100"`,
		// Answers arriving newest first, after typing, or after reopening are dropped.
		"stale_order":  `{"n":1,"text":"Test food 2database","note":"1 food found"}`,
		"stale_typing": `{"n":0,"text":"","note":""}`,
		"stale_reopen": `{"list":{"n":0,"text":"","note":""},"name":"Test stew","grams":"100","rows":1}`,
		// The line a screen reader hears.
		"speech_ai":      `"Test stew: 110 grams, 220 kcal, AI estimate"`,
		"speech_owner":   `"Test stew: 110 grams, 275 kcal"`,
		"speech_partial": `"Test stew: 110 grams, 220 kcal, AI estimate"`,
	}
	if len(got) != len(want) {
		t.Errorf("scenarios: got %d, want %d", len(got), len(want))
	}
	for name, w := range want {
		t.Run(name, func(t *testing.T) {
			var a, b any
			if err := json.Unmarshal(got[name], &a); err != nil {
				t.Fatalf("scenario missing or unreadable: %v", err)
			}
			_ = json.Unmarshal([]byte(w), &b)
			if !reflect.DeepEqual(a, b) {
				t.Errorf("got %s, want %s", got[name], w)
			}
		})
	}
}
