package models

import "testing"

// GYST-241 T2 (c1, c2): the one writer and the one parser of the AI mask kept
// in a saved food's dataset_version. Fictional numbers only.

func fp(v float64) *float64 { return &v }

var allFour = Nutrients{Kcal: fp(1), ProteinG: fp(1), CarbsG: fp(1), FatG: fp(1)}

// An unknown or damaged mask on an ai_estimate row labels every present value:
// a wrong guess may over-label, never under-label (GYST-236 B6).
func TestFoodEstimatedUnknownMaskLabelsEveryPresentValue(t *testing.T) {
	all := EstimatedValues{Kcal: true, ProteinG: true, CarbsG: true, FatG: true}
	for _, mask := range []string{"", "ai:", "ai:kcl", "ai:protein_g,kcal", "ai:kcal,kcal", "ai:kcal,fibre", "kcal", "AI:kcal", "ai:kcal ", "cnf-2026"} {
		if got := FoodEstimated(NutritionProvenanceAIEstimate, mask, allFour); got != all {
			t.Errorf("mask %q labels %+v, want every value", mask, got)
		}
	}
}

// Only an ai_estimate row labels anything; the owner's own rows and the
// databases never do, whatever their dataset_version says.
func TestFoodEstimatedOnlyAIRowsLabel(t *testing.T) {
	for _, prov := range []string{"user", "database", "label", ""} {
		for _, mask := range []string{"ai:kcal", zAllMask, "", "junk"} {
			if FoodEstimated(prov, mask, allFour).Any() {
				t.Errorf("provenance %q with mask %q labels a value", prov, mask)
			}
		}
	}
}

const zAllMask = "ai:kcal,protein_g,carbs_g,fat_g"

// The writer has exactly 15 forms; each parses back to what was written, is
// unique and fits dataset_version (40 characters).
func TestFoodAIMaskFifteenFormsRoundTrip(t *testing.T) {
	seen := map[string]bool{}
	for i := 1; i < 16; i++ {
		e := EstimatedValues{Kcal: i&1 != 0, ProteinG: i&2 != 0, CarbsG: i&4 != 0, FatG: i&8 != 0}
		m := FoodAIMask(e)
		if len(m) > 40 || seen[m] {
			t.Errorf("form %q is too long or repeated", m)
		}
		seen[m] = true
		if got := FoodEstimated(NutritionProvenanceAIEstimate, m, allFour); got != e {
			t.Errorf("mask %q parsed as %+v, want %+v", m, got, e)
		}
	}
	if FoodAIMask(EstimatedValues{}) != "" {
		t.Error("no AI value must write the empty mask")
	}
	if FoodAIMask(EstimatedValues{Kcal: true, FatG: true}) != "ai:kcal,fat_g" {
		t.Error("fixed order kcal, protein_g, carbs_g, fat_g")
	}
}

// A missing value (NULL) is never labelled: there is nothing there to call an
// estimate (RULES 3.2).
func TestFoodEstimatedNeverLabelsMissingValue(t *testing.T) {
	v := Nutrients{Kcal: fp(1), CarbsG: fp(1)}
	got := FoodEstimated(NutritionProvenanceAIEstimate, zAllMask, v)
	if got != (EstimatedValues{Kcal: true, CarbsG: true}) {
		t.Fatalf("got %+v", got)
	}
}

// A linked row is decided by its food alone, whatever the row's own provenance
// or the photo's ai_est_* numbers say (GYST-236 B5).
func TestItemEstimatedLinkedRowFollowsItsFood(t *testing.T) {
	est := Nutrients{Kcal: fp(200), ProteinG: fp(10), CarbsG: fp(20), FatG: fp(6)}
	saved := est // the same numbers as the photo's estimate, from the owner's own food
	got := ItemEstimated(NutritionProvenanceAIEstimate, fp(100), fp(100), saved, est, &FoodLink{Provenance: "user"}, AIKept{})
	if got.Any() {
		t.Fatalf("owner-typed food with numbers equal to the photo's is labelled %+v", got)
	}
	got = ItemEstimated("user", fp(100), fp(100), saved, Nutrients{}, &FoodLink{Provenance: NutritionProvenanceAIEstimate, Mask: "ai:protein_g"}, AIKept{})
	if got != (EstimatedValues{ProteinG: true}) {
		t.Fatalf("one-value AI food labels %+v", got)
	}
}

func TestSavedFoodPrefix(t *testing.T) {
	for _, tc := range []struct {
		provider, id string
		want         bool
	}{{"user", "photo:aa", true}, {"user", "health_food:3", false}, {"cnf", "photo:aa", false}, {"user", "Photo:aa", false}, {"user", "", false}} {
		if got := (NutritionFood{Provider: tc.provider, ProviderID: tc.id}).SavedFood(); got != tc.want {
			t.Errorf("%s/%s = %v", tc.provider, tc.id, got)
		}
	}
}
