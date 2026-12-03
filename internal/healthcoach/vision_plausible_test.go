package healthcoach

import "testing"

// GYST-241 T13 (c6): the two new plausibility bounds, each shown on an
// estimate that every other check lets through (so removing one bound turns
// exactly its case red). Values follow the plan review's R1. Fictional.
//
//	kcal bound:  kcal <= 9 * grams + 1
//	macro bound: protein + carbs + fat <= grams + min(1, grams / 10)
func TestPlausibleEstimateNewBounds(t *testing.T) {
	cases := []struct {
		name  string
		e     FoodEstimate
		grams float64
		keep  bool
	}{
		// Only the kcal bound drops these: the macros fit the portion and
		// calories sit inside the Atwater band.
		{"950 kcal from 100 g of fat in 100 g", FoodEstimate{Kcal: 950, FatG: 100}, 100, false},
		{"25 kcal with no macros in 0.1 g", FoodEstimate{Kcal: 25}, 0.1, false},
		// Only the macro bound drops this: today's grams+1 lets 1.5 g through
		// in 1 g, and 6 kcal matches 4 x 1.5.
		{"1.5 g protein in 1 g", FoodEstimate{Kcal: 6, ProteinG: 1.5}, 1, false},
		// The edges stay: 9 x grams + 1, and grams + min(1, grams/10).
		{"901 kcal from 100 g of fat in 100 g", FoodEstimate{Kcal: 901, FatG: 100}, 100, true},
		{"101 g of carbs in 100 g", FoodEstimate{Kcal: 404, CarbsG: 101}, 100, true},
		{"1.1 g protein in 1 g", FoodEstimate{Kcal: 4.4, ProteinG: 1.1}, 1, true},
		{"just over the kcal edge", FoodEstimate{Kcal: 901.5, FatG: 100}, 100, false},
		{"just over the macro edge", FoodEstimate{Kcal: 408, CarbsG: 102}, 100, false},
	}
	for _, c := range cases {
		if got := plausibleEstimate(c.e, c.grams); got != c.keep {
			t.Errorf("%s: plausible = %v, want %v", c.name, got, c.keep)
		}
	}
}
