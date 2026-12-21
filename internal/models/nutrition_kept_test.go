package models

import "testing"

func i64(v int64) *int64 { return &v }

// GYST-195: the stored decision comes first; anything not decided falls back.
func TestItemEstimatedStoredDecision(t *testing.T) {
	g, base := 50.0, 100.0
	// kcal 500 equals the estimate rescaled to the stored 50 g (rounding case).
	saved := Nutrients{Kcal: fp(500)}
	est := Nutrients{Kcal: fp(1000)}
	cases := []struct {
		name string
		prov string
		kept *int64
		want bool
	}{
		{"NULL user", "user", nil, true},
		{"0 user", "user", i64(0), false},
		{"1 user", "user", i64(1), true},
		{"NULL ai_estimate", NutritionProvenanceAIEstimate, nil, true},
		{"0 ai_estimate falls back", NutritionProvenanceAIEstimate, i64(0), true},
		{"1 ai_estimate", NutritionProvenanceAIEstimate, i64(1), true},
		{"out of range falls back", "user", i64(2), true},
		{"negative falls back", "user", i64(-1), true},
	}
	for _, c := range cases {
		got := ItemEstimated(c.prov, &g, &base, saved, est, nil, AIKept{Kcal: c.kept})
		if got.Kcal != c.want {
			t.Errorf("%s: %v want %v", c.name, got.Kcal, c.want)
		}
	}
	// 1 never creates a label without a saved value; zero or missing grams give nothing.
	if ItemEstimated("user", &g, &base, Nutrients{}, est, nil, AIKept{Kcal: i64(1)}).Kcal {
		t.Error("1 on a cleared value labelled")
	}
	zero := 0.0
	for _, args := range [][2]*float64{{nil, &base}, {&g, nil}, {&zero, &base}, {&g, &zero}} {
		if ItemEstimated("user", args[0], args[1], saved, est, nil, AIKept{Kcal: i64(1)}).Any() {
			t.Errorf("labelled without grams: %v", args)
		}
	}
	// A linked row never reads the columns.
	if ItemEstimated("user", &g, &base, saved, est, &FoodLink{Provenance: "user"}, AIKept{Kcal: i64(1)}).Any() {
		t.Error("linked row read the stored decision")
	}
}
