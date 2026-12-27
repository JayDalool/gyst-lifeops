package services

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-195: the decision made at confirmation is stored per value. Fictional
// values only.

func keptSave(t *testing.T, s *Service, decide bool, items ...CameraItem) []models.DiaryItem {
	t.Helper()
	res, err := s.AddCameraMeal(context.Background(), DiaryActor{}, CameraMeal{IdempotencyKey: newKey(), MealSlot: "dinner", Items: items, Decide: decide})
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.Repo.ListDiaryItems(s.TodayString())
	if err != nil {
		t.Fatal(err)
	}
	var out []models.DiaryItem
	for _, it := range live {
		if it.MealID == res.MealID {
			out = append(out, it)
		}
	}
	return out
}

func kv(p *int64) int {
	if p == nil {
		return -1
	}
	return int(*p)
}

func keptOf(it models.DiaryItem) [4]int {
	k := it.AIKept
	return [4]int{kv(k.Kcal), kv(k.ProteinG), kv(k.CarbsG), kv(k.FatG)}
}

// The reproduced gap: grams 50.04 display kcal 500.4; the owner types 500, and
// the stored 50.0 g rescales the estimate to exactly 500.
func typedKcalItem() CameraItem {
	return CameraItem{Name: "Test stew", Grams: 50.04, AIEstGrams: cp(100), AIEstNutrients: &models.Nutrients{Kcal: cp(1000), ProteinG: cp(40)},
		Nutrients: models.Nutrients{Kcal: cp(500), ProteinG: cp(20)}}
}

func TestCameraTypedValueEqualToRoundedEstimateIsNotLabelled(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	s, _ := diaryService(t)
	it := keptSave(t, s, true, typedKcalItem())[0]
	if got := keptOf(it); got != [4]int{0, 1, -1, -1} {
		t.Fatalf("kept = %v", got)
	}
	e := it.Estimated()
	if e.Kcal || !e.ProteinG {
		t.Fatalf("row label: %+v", e)
	}
	day, err := s.Repo.NutritionDayTotals(s.TodayString(), s.TodayString())
	if err != nil {
		t.Fatal(err)
	}
	est := day[s.TodayString()].Estimated
	if est.Kcal != nil || est.ProteinG == nil || *est.ProteinG != 20 {
		t.Fatalf("day total disagrees with the row: %+v", est)
	}
}

func TestCameraWithoutDecideStoresNothingAndLabelsAsBefore(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	it := keptSave(t, s, false, typedKcalItem())[0]
	if keptOf(it) != [4]int{-1, -1, -1, -1} {
		t.Fatalf("kept = %v", keptOf(it))
	}
	if !it.Estimated().Kcal {
		t.Fatal("old rule must label the value, as before the change")
	}
}

func TestCameraKeptWriterCases(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	est := nut(200, 10, 30, 5)
	base := func(n models.Nutrients) CameraItem {
		return CameraItem{Name: "Test stew", Grams: 150, AIEstGrams: cp(100), AIEstNutrients: est, Nutrients: n}
	}
	t.Run("untouched is all 1", func(t *testing.T) {
		it := keptSave(t, s, true, base(models.Nutrients{Kcal: cp(300), ProteinG: cp(15), CarbsG: cp(45), FatG: cp(7.5)}))[0]
		if keptOf(it) != [4]int{1, 1, 1, 1} {
			t.Fatalf("%v", keptOf(it))
		}
	})
	t.Run("partial edit and cleared", func(t *testing.T) {
		it := keptSave(t, s, true, base(models.Nutrients{Kcal: cp(250), ProteinG: cp(15), CarbsG: cp(45)}))[0]
		if keptOf(it) != [4]int{0, 1, 1, -1} {
			t.Fatalf("%v", keptOf(it))
		}
	})
	t.Run("AI gave no value", func(t *testing.T) {
		it := keptSave(t, s, true, CameraItem{Name: "Test stew", Grams: 100, AIEstGrams: cp(100), AIEstNutrients: &models.Nutrients{Kcal: cp(100)},
			Nutrients: models.Nutrients{Kcal: cp(100), ProteinG: cp(9)}})[0]
		if keptOf(it) != [4]int{1, -1, -1, -1} {
			t.Fatalf("%v", keptOf(it))
		}
	})
	t.Run("catalogue match, no estimate, hand added", func(t *testing.T) {
		food := catalogueFood(t, s, "lent-k", "Test lentils", fp(100), fp(8), nil)
		v := food.Version
		got := keptSave(t, s, true,
			CameraItem{Name: "Test lentils", Grams: 100, AIEstGrams: cp(100), AIEstNutrients: nut(100, 8, 1, 1), FoodID: &food.ID, FoodVersion: &v, NutritionProv: "database", Nutrients: models.Nutrients{Kcal: cp(100), ProteinG: cp(8)}},
			CameraItem{Name: "Hand added oil", Grams: 10, Nutrients: models.Nutrients{Kcal: cp(90)}},
			CameraItem{Name: "No estimate grams", Grams: 50, AIEstNutrients: nut(100, 1, 1, 1)})
		for _, it := range got {
			if keptOf(it) != [4]int{-1, -1, -1, -1} {
				t.Fatalf("%s: %v", it.Name, keptOf(it))
			}
		}
	})
}

// Every stored 1 must also hold under the old rule at the stored grams, so the
// previous binary labels it too after a rollback; a label is lost only where the
// posted value differs from the displayed one.
// Still 1000 random reviews, saved 20 to a meal (the per-meal cap): one write
// per review made this the slowest test in the package and, with -race, pushed
// the package over CI's 10-minute limit (GYST-195). Each case is found again by
// its own name, so no case is checked against another's row.
func TestCameraKeptPropertyOverManyReviews(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	rng := rand.New(rand.NewSource(195))
	type reviewCase struct {
		typed [4]bool
		grams float64
	}
	for batch := 0; batch < 50; batch++ {
		var items []CameraItem
		cases := map[string]reviewCase{}
		for n := 0; n < maxCameraItems; n++ {
			i := batch*maxCameraItems + n
			places := []float64{10, 100, 1000}[rng.Intn(3)]
			grams := math.Round((0.05+rng.Float64()*400)*places) / places
			if grams <= 0 {
				continue
			}
			est := nut(float64(50+rng.Intn(900)), float64(1+rng.Intn(50)), float64(1+rng.Intn(80)), float64(1+rng.Intn(40)))
			shown := RoundNutrients(CameraScale(*est, grams, 100))
			posted := models.Nutrients{Kcal: shown.Kcal, ProteinG: shown.ProteinG, CarbsG: shown.CarbsG, FatG: shown.FatG}
			typed := [4]bool{rng.Intn(3) == 0, rng.Intn(3) == 0, rng.Intn(3) == 0, rng.Intn(3) == 0}
			for f, p := range []**float64{&posted.Kcal, &posted.ProteinG, &posted.CarbsG, &posted.FatG} {
				if typed[f] {
					v := math.Round(**p/1) + 0.0
					if v == **p {
						v += 1
					}
					*p = &v
				}
			}
			name := fmt.Sprintf("Prop %d", i)
			cases[name] = reviewCase{typed: typed, grams: grams}
			items = append(items, CameraItem{Name: name, Grams: grams, AIEstGrams: cp(100), AIEstNutrients: est, Nutrients: posted})
		}
		got := keptSave(t, s, true, items...)
		seen := 0
		for _, it := range got {
			c, ok := cases[it.Name]
			if !ok {
				continue
			}
			seen++
			e := it.Estimated()
			labelled := [4]bool{e.Kcal, e.ProteinG, e.CarbsG, e.FatG}
			old := models.EstimatedValues{
				Kcal:     models.EstimateHolds(it.Kcal, it.AIEstKcal, *it.Grams, *it.AIEstGrams),
				ProteinG: models.EstimateHolds(it.ProteinG, it.AIEstProteinG, *it.Grams, *it.AIEstGrams),
				CarbsG:   models.EstimateHolds(it.CarbsG, it.AIEstCarbsG, *it.Grams, *it.AIEstGrams),
				FatG:     models.EstimateHolds(it.FatG, it.AIEstFatG, *it.Grams, *it.AIEstGrams),
			}
			oldL := [4]bool{old.Kcal, old.ProteinG, old.CarbsG, old.FatG}
			for f := range labelled {
				if labelled[f] == c.typed[f] {
					t.Fatalf("%s field %d: labelled %v but typed %v (grams %v)", it.Name, f, labelled[f], c.typed[f], c.grams)
				}
				if labelled[f] && !oldL[f] {
					t.Fatalf("%s field %d labelled but not under the old rule", it.Name, f)
				}
			}
		}
		if seen != len(cases) {
			t.Fatalf("batch %d: read back %d of %d saved reviews", batch, seen, len(cases))
		}
	}
}
