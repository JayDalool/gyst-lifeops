package services

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"lifeops-tracker/internal/models"
)

// My foods in the food photo (GYST-181). The photo scales a food by grams, so a
// My food takes part in matching and Swap by grams only when it has a serving
// weight and a known calorie figure (spec b2-3 section 8). A food without a
// weight is still offered in Swap/Add, by the serving, and says what is missing.

// MyFoodGramEligible: active, weight set, calories known.
func MyFoodGramEligible(f models.HealthFood) bool {
	return f.Active && f.ServingGrams != nil && *f.ServingGrams > 0 && f.Kcal != nil
}

// MyFoodServingOnly: active, no weight, at least one nutrient.
func MyFoodServingOnly(f models.HealthFood) bool {
	return f.Active && f.ServingGrams == nil &&
		(f.Kcal != nil || f.ProteinG != nil || f.CarbsG != nil || f.FatG != nil || f.FiberG != nil)
}

// MyFoodPer100 is the food's nutrients per 100 g: value x 100 / weight, with
// no intermediate rounding. It is false for a food that is not gram-eligible.
func MyFoodPer100(f models.HealthFood) (models.Nutrients, bool) {
	if !MyFoodGramEligible(f) {
		return models.Nutrients{}, false
	}
	w := *f.ServingGrams
	per := func(v *float64) *float64 {
		if v == nil {
			return nil
		}
		x := *v * 100 / w
		return &x
	}
	return models.Nutrients{Kcal: per(f.Kcal), ProteinG: per(f.ProteinG), CarbsG: per(f.CarbsG), FatG: per(f.FatG), FiberG: per(f.FiberG)}, true
}

func myFoodChoice(f models.HealthFood) FoodChoice {
	return FoodChoice{Ref: "hf:" + strconv.FormatInt(f.ID, 10), NutritionFood: healthFoodAsCatalogue(f)}
}

// MyFoodsByName returns the gram-eligible My foods whose normalized name is
// exactly name (the photo's own item name). Weightless foods are never
// auto-matched. It only reads.
func (s *Service) MyFoodsByName(name string) ([]FoodChoice, error) {
	want := NormalizeFoodName(name)
	if want == "" {
		return nil, nil
	}
	mine, err := s.Repo.ListHealthFoods(false)
	if err != nil {
		return nil, err
	}
	var out []FoodChoice
	for _, f := range mine {
		if MyFoodGramEligible(f) && NormalizeFoodName(f.Name) == want {
			out = append(out, myFoodChoice(f))
		}
	}
	return out, nil
}

// SearchPhotoFoods is the photo review's Swap/Add search: live My foods that
// contain the query come first (gram-eligible or serving-only; others are left
// out here, before the caller's cap), then catalogue rows a gram row can be
// scaled from. It only reads.
func (s *Service) SearchPhotoFoods(ctx context.Context, query string) ([]FoodChoice, error) {
	q := NormalizeFoodName(query)
	if q == "" || utf8.RuneCountInString(q) > diarySearchMaxChars {
		return nil, healthInvalid("search text must be 1 to 80 characters")
	}
	mine, err := s.Repo.ListHealthFoods(false)
	if err != nil {
		return nil, err
	}
	cat, err := s.SearchCatalogueFoods(ctx, query)
	if err != nil {
		return nil, err
	}
	var out []FoodChoice
	seen := map[string]bool{}
	// A saved food whose whole name is the query never falls behind a long run of
	// My foods, as in the Add search (GYST-236 B9).
	for _, c := range cat {
		if c.SavedFood() && c.NormalizedName == q {
			seen[c.Ref] = true
			out = append(out, c)
		}
	}
	for _, f := range mine {
		if !strings.Contains(NormalizeFoodName(f.Name), q) || !(MyFoodGramEligible(f) || MyFoodServingOnly(f)) {
			continue
		}
		c := myFoodChoice(f)
		if seen[c.Ref] {
			continue
		}
		seen[c.Ref] = true
		out = append(out, c)
	}
	for _, c := range cat {
		if !seen[c.Ref] {
			seen[c.Ref] = true
			out = append(out, c)
		}
	}
	return out, nil
}
