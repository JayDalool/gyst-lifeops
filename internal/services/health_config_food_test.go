package services

import (
	"testing"

	"lifeops-tracker/internal/models"
)

func TestParseHealthFoodKeepsTypedDecimals(t *testing.T) {
	cases := []struct {
		name, typed string
		want        float64
	}{
		{"small amount", "0.04", 0.04},
		{"true zero", "0", 0},
		{"decimal comma", "1,25", 1.25},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			food, err := ParseHealthFood(HealthFoodForm{Name: "Test food", Fat: c.typed})
			if err != nil {
				t.Fatalf("ParseHealthFood: %v", err)
			}
			if food.FatG == nil || *food.FatG != c.want {
				t.Fatalf("typed %q: got %v, want %v", c.typed, food.FatG, c.want)
			}
		})
	}
}

func TestFoodFormOfDoesNotRoundStoredValue(t *testing.T) {
	v := 0.04
	form := FoodFormOf(models.HealthFood{Name: "Test food", FatG: &v})
	if form.Fat != "0.04" {
		t.Fatalf("got %q, want 0.04", form.Fat)
	}
}
