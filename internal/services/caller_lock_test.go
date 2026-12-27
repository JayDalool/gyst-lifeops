package services

import (
	"context"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-207 c2 (callers): a write that fails on its context leaves no held write
// lock, and the next write on the pool persists. Fictional data only.

func TestCancelledDiaryWriteLeavesNoLockAndNextWritePersists(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	kcal := 250.0
	food := catalogueFood(t, s, "lock-oats", "Test oats", &kcal, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.AddDiaryItem(ctx, DiaryActor{}, models.NewDiaryItem{
		IdempotencyKey: newKey(), MealSlot: "breakfast", FoodID: food.ID, Unit: "g", Amount: 10,
	}); err == nil {
		t.Fatal("a write with a cancelled context must fail")
	}
	before, err := s.Repo.ListDiaryItems(s.TodayString())
	if err != nil {
		t.Fatal(err)
	}
	addOats(t, s, food, 50)
	after, err := s.Repo.ListDiaryItems(s.TodayString())
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("next write did not persist: before %d, after %d", len(before), len(after))
	}
}

func TestCancelledCameraSaveLeavesNoLockAndNextSavePersists(t *testing.T) {
	t.Parallel()
	s, _ := diaryService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.AddCameraMeal(ctx, DiaryActor{}, CameraMeal{IdempotencyKey: newKey(), MealSlot: "dinner",
		Items: []CameraItem{{Name: "Test stew", Grams: 100, Nutrients: models.Nutrients{Kcal: cp(200)}}}}); err == nil {
		t.Fatal("a camera save with a cancelled context must fail")
	}
	if items := cameraSave(t, s, nil, CameraItem{Name: "Test stew", Grams: 100, Nutrients: models.Nutrients{Kcal: cp(200)}}); len(items) != 1 {
		t.Fatalf("next camera save did not persist: %d items", len(items))
	}
}
