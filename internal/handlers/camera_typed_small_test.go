package handlers

import (
	"encoding/json"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/healthcoach"
)

// GYST-193: a nutrient the owner typed comes back exactly as typed when the
// portion returns, a small positive value is never shown or saved as 0, and the
// meal line says when foods have no protein. Runs the real food-camera.js on a
// small DOM (testdata/food_camera_typed_small.cjs) and posts what it posted
// through the real confirm route. Fictional values only. Fails when node is not
// installed: a skipped check would pass a wrong fix.
func TestCameraTypedSmallValuesKeepTheirText(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required to run web/static/js/food-camera.js: %v", err)
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	script, _ := filepath.Abs(filepath.Join("testdata", "food_camera_typed_small.cjs"))
	raw, err := exec.Command(node, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, raw)
	}
	var got map[string]struct {
		Item  map[string]any    `json:"item"`
		Shown map[string]string `json:"shown"`
		Tags  []string          `json:"tags"`
		Total string            `json:"total"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	posted := func(name, k string) any {
		g, ok := got[name]
		if !ok || g.Item == nil {
			t.Fatalf("%s: no result", name)
		}
		return g.Item[k]
	}
	// name, protein shown, fat shown, protein posted, fat posted (nil = null)
	f := func(v float64) *float64 { return &v }
	cases := []struct {
		name                  string
		protShown, fatShown   string
		protPosted, fatPosted *float64
		grams                 float64
	}{
		{"c1_slider", "0.04", "1.25", f(0.04), f(1.25), 30},
		{"c1_reset", "0.04", "1.25", f(0.04), f(1.25), 30},
		{"c1_step", "0.04", "1.25", f(0.04), f(1.25), 30},
		{"c1_grams", "0.04", "1.25", f(0.04), f(1.25), 30},
		{"c1_comma", "", "1,25", nil, f(1.25), 30},
		{"c2_x05", "0.02", "0.6", f(0.02), f(0.6), 15},
		{"c2_x07", "0.028", "0.9", f(0.028), f(0.9), 21},
		{"c2_x2", "0.08", "2.5", f(0.08), f(2.5), 60},
		{"c2_blank", "", "1.9", nil, f(1.9), 45},
		{"c2_zero", "0", "", f(0), nil, 30},
		{"c3", "0.04", "", f(0.04), nil, 45},
	}
	for _, c := range cases {
		g := got[c.name]
		if g.Shown["protein_g"] != c.protShown || g.Shown["fat_g"] != c.fatShown {
			t.Errorf("%s: shows protein %q fat %q, want %q and %q", c.name, g.Shown["protein_g"], g.Shown["fat_g"], c.protShown, c.fatShown)
		}
		if gr, _ := posted(c.name, "grams").(float64); gr != c.grams {
			t.Errorf("%s: posted %v g, want %v", c.name, gr, c.grams)
		}
		for k, want := range map[string]*float64{"protein_g": c.protPosted, "fat_g": c.fatPosted} {
			v := posted(c.name, k)
			if want == nil {
				if v != nil {
					t.Errorf("%s: posted %s = %v, want null (blank is not 0)", c.name, k, v)
				}
				continue
			}
			if n, ok := v.(float64); !ok || math.Abs(n-*want) > 1e-9 {
				t.Errorf("%s: posted %s = %v, want %v", c.name, k, v, *want)
			}
		}
	}

	// Swap: the database food's values show, never the typed 0.04 / 1.25.
	for name, want := range map[string][2]string{"swap": {"3.9", "2.1"}, "swap_x15": {"5.9", "3.2"}} {
		g := got[name]
		if g.Shown["protein_g"] != want[0] || g.Shown["fat_g"] != want[1] {
			t.Errorf("%s: shows protein %q fat %q after Swap, want %q and %q", name, g.Shown["protein_g"], g.Shown["fat_g"], want[0], want[1])
		}
	}

	// c5: the meal line.
	if l := got["c5_missing"].Total; !strings.Contains(l, "7 g protein (plus foods with no protein)") {
		t.Errorf("meal line %q does not say a food has no protein", l)
	}
	if l := got["c5_small_one"].Total; !strings.Contains(l, "0.04 g protein") || strings.Contains(l, " 0 g protein") {
		t.Errorf("meal line %q must show the small protein, not 0", l)
	}
	if l := got["c5_small"].Total; !strings.Contains(l, "0.08 g protein") || strings.Contains(l, "plus foods with no protein") {
		t.Errorf("meal line %q must sum the small values and name no missing food", l)
	}

	// c6: an AI food where only protein was typed keeps the AI label on the
	// other three values, at x1.5 and back at x1, and the stored row agrees.
	est := healthcoach.FoodEstimate{Kcal: 130, ProteinG: 2.7, CarbsG: 28, FatG: 0.3}
	for _, name := range []string{"c6_ai", "c6_ai_x15"} {
		g := got[name]
		if len(g.Tags) < 3 || !strings.Contains(g.Tags[2], "AI estimate for calories, carbs, fat") {
			t.Errorf("%s: tags %v lose the AI label of kcal, carbs and fat", name, g.Tags)
		}
		if g.Shown["protein_g"] == "0" || g.Shown["protein_g"] == "" {
			t.Errorf("%s: typed protein shown as %q", name, g.Shown["protein_g"])
		}
		stored := confirmStored(t, name, 100, est, scriptPost{Item: g.Item, Portion: 1})
		if stored.ProteinG == nil || *stored.ProteinG <= 0 {
			t.Errorf("%s: stored protein %v, want above 0", name, stored.ProteinG)
		}
		e := stored.Estimated()
		if !e.Kcal || !e.CarbsG || !e.FatG || e.ProteinG {
			t.Errorf("%s: stored labels %+v, want kcal, carbs and fat as the AI's and protein as the owner's", name, e)
		}
	}
}
