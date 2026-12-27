package services

import (
	"context"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-195 (plan tests): retry, archive/restore and the drop-one-field
// mutations. Fictional values only.

func keptSaveOne(t *testing.T, s *Service, key string, it CameraItem) (DiaryResult, models.DiaryItem) {
	t.Helper()
	res, err := s.AddCameraMeal(context.Background(), DiaryActor{}, CameraMeal{IdempotencyKey: key, MealSlot: "dinner", Items: []CameraItem{it}, Decide: true})
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.Repo.ListDiaryItems(s.TodayString())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range live {
		if d.MealID == res.MealID {
			return res, d
		}
	}
	t.Fatal("saved item not listed")
	return res, models.DiaryItem{}
}

// A retried confirm (same idempotency key) with other values must not change
// the stored values or the decision; archive then restore must keep the four
// columns. Without this a retry could rewrite a label.
func TestCameraKeptSurvivesRetryAndArchiveRestore(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	key := newKey()
	res, first := keptSaveOne(t, s, key, typedKcalItem())
	want := keptOf(first)
	if want != [4]int{0, 1, -1, -1} {
		t.Fatalf("first save kept %v", want)
	}

	other := typedKcalItem()
	other.Nutrients = models.Nutrients{Kcal: cp(500.4), ProteinG: cp(20.0)} // all untouched this time
	again, second := keptSaveOne(t, s, key, other)
	if again.Created || again.MealID != res.MealID {
		t.Fatalf("retry created a meal: %+v", again)
	}
	if keptOf(second) != want || *second.Kcal != *first.Kcal || second.Estimated().Kcal {
		t.Fatalf("retry changed the stored decision: kept %v kcal %v", keptOf(second), *second.Kcal)
	}

	ctx := context.Background()
	if err := s.ArchiveDiaryItem(ctx, DiaryActor{}, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreDiaryItem(ctx, DiaryActor{}, first.ID); err != nil {
		t.Fatal(err)
	}
	live, err := s.Repo.ListDiaryItems(s.TodayString())
	if err != nil || len(live) != 1 {
		t.Fatalf("after restore: %d items, %v", len(live), err)
	}
	if keptOf(live[0]) != want || live[0].Estimated().Kcal || !live[0].Estimated().ProteinG {
		t.Fatalf("restore lost the decision: kept %v, label %+v", keptOf(live[0]), live[0].Estimated())
	}
}

// Drop the decision of one field at a time (the plan's writer mutation): that
// field falls back to the old rule and the other three keep theirs. The first
// scenario types a value equal to the rescaled estimate in every field, where
// the decision (0) and the old rule (labelled) disagree, so the fallback shows.
func TestCameraKeptDropOneFieldFallsBackToOldRule(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	est := nut(1000, 300, 200, 150) // at 50.04 g the display and the stored 50.0 g differ in every field
	typedAll := models.Nutrients{Kcal: cp(500), ProteinG: cp(150), CarbsG: cp(100), FatG: cp(75)}
	_, typed := keptSaveOne(t, s, newKey(), CameraItem{Name: "Test stew", Grams: 50.04, AIEstGrams: cp(100), AIEstNutrients: est, Nutrients: typedAll})
	if keptOf(typed) != [4]int{0, 0, 0, 0} || typed.Estimated().Any() {
		t.Fatalf("setup: kept %v label %+v", keptOf(typed), typed.Estimated())
	}
	_, untouched := keptSaveOne(t, s, newKey(), CameraItem{Name: "Test stew", Grams: 50.04, AIEstGrams: cp(100), AIEstNutrients: est,
		Nutrients: models.Nutrients{Kcal: cp(500.4), ProteinG: cp(150.1), CarbsG: cp(100.1), FatG: cp(75.1)}})
	if keptOf(untouched) != [4]int{1, 1, 1, 1} {
		t.Fatalf("setup: kept %v", keptOf(untouched))
	}

	pick := func(e models.EstimatedValues) [4]bool { return [4]bool{e.Kcal, e.ProteinG, e.CarbsG, e.FatG} }
	for f, name := range []string{"kcal", "protein_g", "carbs_g", "fat_g"} {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct {
				label string
				item  models.DiaryItem
				base  [4]bool
			}{{"typed", typed, [4]bool{}}, {"untouched", untouched, [4]bool{true, true, true, true}}} {
				it := c.item
				slots := []**int64{&it.AIKept.Kcal, &it.AIKept.ProteinG, &it.AIKept.CarbsG, &it.AIKept.FatG}
				*slots[f] = nil
				got := pick(it.Estimated())
				// The dropped field uses the old rule; both rows hold under it
				// here (typed equals the stored-grams rescale; untouched is the
				// server's own scaling).
				want := c.base
				want[f] = true
				if got != want {
					t.Errorf("%s with %s dropped: %v want %v", c.label, name, got, want)
				}
			}
		})
	}
}

// GYST-195 review F1: the "left as shown" test is exact to float noise (1e-6),
// not to the review's 0.1 step. A typed 500.35 against a displayed 500.4 differs
// by 0.05, inside the server's 0.11 accept window, and is the owner's number:
// kept 0, stored as typed, not labelled. A tolerance as wide as 0.09 would call
// it kept and rewrite it to the server's scaling.
func TestCameraKeptValueWithinOneStepOfDisplayedIsTyped(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	it := typedKcalItem() // grams 50.04: displays kcal 500.4 and protein 20.0
	it.Nutrients = models.Nutrients{Kcal: cp(500.35), ProteinG: cp(20)}
	_, got := keptSaveOne(t, s, newKey(), it)
	if keptOf(got) != [4]int{0, 1, -1, -1} {
		t.Fatalf("kept %v", keptOf(got))
	}
	if got.Kcal == nil || *got.Kcal != 500.35 {
		t.Fatalf("typed kcal was not stored as typed: %v", got.Kcal)
	}
	if e := got.Estimated(); e.Kcal || !e.ProteinG {
		t.Fatalf("label %+v", e)
	}
}

// GYST-195 review F3: grams 50.05 display 500.5 kcal, but the stored grams round
// to 50.1, where the estimate rescales to 501.0. Leaving the shown 500.5 is kept
// (stored as 501.0, still the AI's); typing 501.0 is the owner's number even
// though it equals the rescale at the stored grams.
func TestCameraKeptHalfStepGramsRounding(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	mk := func(kcal float64) CameraItem {
		return CameraItem{Name: "Test stew", Grams: 50.05, AIEstGrams: cp(100), AIEstNutrients: &models.Nutrients{Kcal: cp(1000), ProteinG: cp(40)},
			Nutrients: models.Nutrients{Kcal: cp(kcal), ProteinG: cp(20.0)}}
	}
	_, shown := keptSaveOne(t, s, newKey(), mk(500.5))
	if shown.Grams == nil || *shown.Grams != 50.1 {
		t.Fatalf("stored grams %v, want 50.1", shown.Grams)
	}
	if shown.Kcal == nil || *shown.Kcal != 501 || kv(shown.AIKept.Kcal) != 1 || !shown.Estimated().Kcal {
		t.Fatalf("left as shown: kcal %v kept %v label %+v", shown.Kcal, keptOf(shown), shown.Estimated())
	}
	_, typed := keptSaveOne(t, s, newKey(), mk(501))
	if typed.Kcal == nil || *typed.Kcal != 501 || kv(typed.AIKept.Kcal) != 0 || typed.Estimated().Kcal {
		t.Fatalf("typed 501: kcal %v kept %v label %+v", typed.Kcal, keptOf(typed), typed.Estimated())
	}
}
