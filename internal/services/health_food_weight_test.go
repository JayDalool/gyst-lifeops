package services

import (
	"strings"
	"testing"
)

// GYST-181: serving weight and per-100 g typing for My foods. Fictional values.

func weightForm(grams string) HealthFoodForm {
	return HealthFoodForm{Name: "Test powder", Serving: "1 scoop", ServingGrams: grams, Kcal: "120", Active: true}
}

func TestParseHealthFoodWeight(t *testing.T) {
	f, err := ParseHealthFood(weightForm(""))
	if err != nil || f.ServingGrams != nil {
		t.Fatalf("blank weight must stay unknown (nil): %v %v", f.ServingGrams, err)
	}
	for in, want := range map[string]float64{"1": 1, "5000": 5000, "30,5": 30.5, "30.04": 30, "30.06": 30.1} {
		f, err := ParseHealthFood(weightForm(in))
		if err != nil || f.ServingGrams == nil || *f.ServingGrams != want {
			t.Errorf("weight %q: %v %v, want %v", in, f.ServingGrams, err, want)
		}
	}
	for _, bad := range []string{"0.99", "5000.01", "0", "-1", "NaN", "Inf", "1e400", "thirty", "30 g"} {
		_, err := ParseHealthFood(weightForm(bad))
		if err == nil || !strings.Contains(err.Error(), "Weight is a number of grams from 1 to 5000") {
			t.Errorf("weight %q accepted: %v", bad, err)
		}
	}
}

func TestParseHealthFoodPer100(t *testing.T) {
	form := HealthFoodForm{Name: "Test powder", ServingGrams: "40", Basis: FoodBasisPer100, Kcal: "250", Protein: "0", Active: true}
	f, err := ParseHealthFood(form)
	if err != nil || f.Kcal == nil || *f.Kcal != 100 {
		t.Fatalf("250 kcal per 100 g at 40 g must store 100: %v %v", f.Kcal, err)
	}
	if f.ProteinG == nil || *f.ProteinG != 0 || f.CarbsG != nil {
		t.Fatalf("zero stays 0 and blank stays nil: %+v", f)
	}
	// Converted from the typed value and kept (GYST-348: storage keeps what was typed, display rounds).
	form.Kcal = "333.33"
	if f, err = ParseHealthFood(form); err != nil || *f.Kcal != 133.332 {
		t.Fatalf("333.33 per 100 g at 40 g: %v %v", f.Kcal, err)
	}
	form.ServingGrams = ""
	if _, err = ParseHealthFood(form); err == nil {
		t.Fatal("per 100 g without a weight must be refused")
	}
	form.ServingGrams, form.Kcal = "5000", "250" // 12500 kcal per serving > 10000
	if _, err = ParseHealthFood(form); err == nil {
		t.Fatal("a converted value over the per-serving limit must be refused")
	}
	// Per serving (the default basis) keeps the typed number untouched.
	form.Basis, form.Kcal = "", "250"
	if f, err = ParseHealthFood(form); err != nil || *f.Kcal != 250 {
		t.Fatalf("per serving: %v %v", f.Kcal, err)
	}
}

func TestGramsGuess(t *testing.T) {
	for in, want := range map[string]float64{"30g": 30, "1 scoop (30 g)": 30, "30,5 g": 30.5, "30 G": 30} {
		if g, ok := GramsGuess(in); !ok || g != want {
			t.Errorf("%q: %v %v, want %v", in, g, ok, want)
		}
	}
	for _, in := range []string{"2 kg", "500 mg", "0 g", "6000 g", "no number", "30 gallons", ""} {
		if g, ok := GramsGuess(in); ok {
			t.Errorf("%q must give no guess, got %v", in, g)
		}
	}
}

func TestFoodFormOfNeverShowsZeroForUnknownWeight(t *testing.T) {
	f, _ := ParseHealthFood(weightForm(""))
	if got := FoodFormOf(f).ServingGrams; got != "" {
		t.Fatalf("unknown weight must be a blank field, got %q", got)
	}
	f, _ = ParseHealthFood(weightForm("30"))
	if got := FoodFormOf(f).ServingGrams; got != "30" {
		t.Fatalf("got %q", got)
	}
}

func TestMyFoodEligibility(t *testing.T) {
	f, _ := ParseHealthFood(weightForm("40"))
	f.Active = true
	if !MyFoodGramEligible(f) || MyFoodServingOnly(f) {
		t.Fatal("weight and kcal = by grams")
	}
	per, _ := MyFoodPer100(f) // 120 kcal at 40 g
	if *per.Kcal != 300 {
		t.Fatalf("per 100 g: %v", *per.Kcal)
	}
	noKcal := f
	noKcal.Kcal = nil
	if MyFoodGramEligible(noKcal) {
		t.Fatal("kcal unknown is not gram-eligible")
	}
	none := f
	none.ServingGrams = nil
	if MyFoodGramEligible(none) || !MyFoodServingOnly(none) {
		t.Fatal("no weight = serving only")
	}
	off := f
	off.Active = false
	if MyFoodGramEligible(off) || MyFoodServingOnly(off) {
		t.Fatal("inactive is never offered")
	}
}
