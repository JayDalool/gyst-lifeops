package services

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"lifeops-tracker/internal/models"
)

// Daily checklist and My foods (Issue #59). Validation mirrors the table
// constraints so users get a sentence instead of a constraint error.

func (s *Service) AddHealthChecklistItem(name, kind string) (models.HealthChecklistItem, error) {
	item := models.HealthChecklistItem{Name: strings.TrimSpace(name), Kind: kind}
	if item.Name == "" {
		return item, healthInvalid("Give the item a name")
	}
	if utf8.RuneCountInString(item.Name) > 80 {
		return item, healthInvalid("Item names can be at most 80 characters")
	}
	if kind != "habit" && kind != "protein" {
		return item, healthInvalid("Choose a habit or the protein target")
	}
	if kind == "protein" {
		exists, err := s.Repo.HasActiveProteinItem()
		if err != nil {
			return item, err
		}
		if exists {
			return item, healthInvalid("You already have a protein target")
		}
	}
	return item, s.Repo.CreateHealthChecklistItem(&item)
}

// HealthFoodForm is the food form as typed, kept for re-display on errors.
type HealthFoodForm struct {
	Name, Serving, Kcal, Protein, Carbs, Fat, Fiber, Notes string
	// ServingGrams is the serving weight as typed (blank = unknown). Basis is
	// "per100" when the macros were typed per 100 g; anything else is per serving
	// (GYST-181).
	ServingGrams, Basis string
	Active              bool
}

// FoodBasisPer100 is the form's choice to type macros per 100 g.
const FoodBasisPer100 = "per100"

// Serving weight limits in grams (GYST-181).
const (
	MinServingGrams = 1.0
	MaxServingGrams = 5000.0
)

func FoodFormOf(f models.HealthFood) HealthFoodForm {
	num := func(v *float64) string {
		if v == nil {
			return ""
		}
		return strconv.FormatFloat(*v, 'f', -1, 64)
	}
	return HealthFoodForm{Name: f.Name, Serving: f.Serving, Kcal: num(f.Kcal), Protein: num(f.ProteinG), Carbs: num(f.CarbsG), Fat: num(f.FatG), Fiber: num(f.FiberG), Notes: f.Notes, ServingGrams: num(f.ServingGrams), Active: f.Active}
}

var gramsGuessRE = regexp.MustCompile(`(?i)(\d+(?:[.,]\d+)?)\s?g\b`)

// GramsGuess reads a weight out of the serving text: the first number followed
// by an optional space and the unit g (not kg or mg), from 1 to 5000. It only
// proposes a value for the form; nothing saves it by itself (GYST-181).
func GramsGuess(serving string) (float64, bool) {
	m := gramsGuessRE.FindStringSubmatch(serving)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(m[1], ",", "."), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < MinServingGrams || v > MaxServingGrams {
		return 0, false
	}
	return v, true
}

// ParseHealthFood validates the form. Blank numbers stay unknown (nil).
func ParseHealthFood(form HealthFoodForm) (models.HealthFood, error) {
	food := models.HealthFood{Name: strings.TrimSpace(form.Name), Serving: strings.TrimSpace(form.Serving), Notes: strings.TrimSpace(form.Notes), Active: form.Active}
	switch {
	case food.Name == "":
		return food, healthInvalid("Give the food a name")
	case utf8.RuneCountInString(food.Name) > 120:
		return food, healthInvalid("Food names can be at most 120 characters")
	case utf8.RuneCountInString(food.Serving) > 80:
		return food, healthInvalid("Serving can be at most 80 characters")
	case utf8.RuneCountInString(food.Notes) > 500:
		return food, healthInvalid("Notes can be at most 500 characters")
	}
	fields := []struct {
		label, raw string
		max        float64
		dst        **float64
	}{
		{"Calories", form.Kcal, 10000, &food.Kcal}, {"Protein", form.Protein, 1000, &food.ProteinG},
		{"Carbs", form.Carbs, 1000, &food.CarbsG}, {"Fat", form.Fat, 1000, &food.FatG}, {"Fiber", form.Fiber, 1000, &food.FiberG},
	}
	// The weight is checked before rounding, so 0.99 and 5000.01 are refused.
	if raw := strings.ReplaceAll(strings.TrimSpace(form.ServingGrams), ",", "."); raw != "" {
		w, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(w) || math.IsInf(w, 0) || w < MinServingGrams || w > MaxServingGrams {
			return food, healthInvalid("Weight is a number of grams from 1 to 5000")
		}
		w = math.Round(w*10) / 10
		food.ServingGrams = &w
	}
	per100 := form.Basis == FoodBasisPer100
	if per100 && food.ServingGrams == nil {
		return food, healthInvalid("Add the serving weight to type values per 100 g")
	}
	for _, f := range fields {
		raw := strings.ReplaceAll(strings.TrimSpace(f.raw), ",", ".")
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return food, healthInvalid(f.label + " must be a number from 0 to " + strconv.FormatFloat(f.max, 'f', -1, 64))
		}
		if per100 {
			// Typed unrounded, converted once, then held to the per-serving limits.
			// Only float noise is trimmed: like a typed value, a converted one is not
			// rounded to 0.1 (GYST-348), so a small per 100 g figure is not lost.
			v = math.Round(v**food.ServingGrams/100*1e6) / 1e6
		}
		if v > f.max {
			return food, healthInvalid(f.label + " must be a number from 0 to " + strconv.FormatFloat(f.max, 'f', -1, 64))
		}
		// Keep the value as typed: rounding here turned 0.04 g into 0. Display
		// code rounds; storage is REAL so nothing is lost.
		*f.dst = &v
	}
	return food, nil
}
