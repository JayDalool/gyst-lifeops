package services

import (
	"testing"

	"lifeops-tracker/internal/models"
)

// A value the owner changes leaves the AI mask, whichever of the four it is.
// Red when a changed value keeps its AI bit (M30 of the mutation log).
func TestEditSavedFoodEachChangedValueLeavesTheMask(t *testing.T) {
	for _, tc := range []struct {
		field, want string
	}{
		{"kcal", "ai:protein_g,carbs_g,fat_g"}, {"protein", "ai:kcal,carbs_g,fat_g"},
		{"carbs", "ai:kcal,protein_g,fat_g"}, {"fat", "ai:kcal,protein_g,carbs_g"},
	} {
		s, _ := savedSvc(t)
		f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10), CarbsG: cp(20), FatG: cp(6)})
		in := post(f)
		switch tc.field {
		case "kcal":
			in.Kcal = "210"
		case "protein":
			in.Protein = "11"
		case "carbs":
			in.Carbs = "21"
		case "fat":
			in.Fat = "7"
		}
		out, err := edited(t, s, f, in)
		if err != nil || out.DatasetVersion != tc.want || out.DataProvenance != "ai_estimate" {
			t.Errorf("%s: %v %+v", tc.field, err, out)
		}
	}
}
