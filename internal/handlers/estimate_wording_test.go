package handlers

import (
	"context"
	"html"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/services"
)

const wordingFoodName = "Test barley stew"

func estimateWordingFixture(t *testing.T, mask string, logFood bool) *Handler {
	t.Helper()
	h, _ := diaryHandlerWithSyncedDay(t)
	provenance := "ai_estimate"
	if mask == "" {
		provenance = "user"
	}
	food := zFood(t, h, "photo:wording", wordingFoodName, provenance, mask, zN(200, 10, 20, 6))
	if logFood {
		_, err := h.Service.AddDiaryItem(context.Background(), services.DiaryActor{}, models.NewDiaryItem{
			IdempotencyKey: strings.Repeat("b", 32), MealSlot: "breakfast", FoodID: food.ID, Unit: "g", Amount: 100,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func TestTodayFoodRemainingEstimateWording(t *testing.T) {
	for _, mask := range []string{zAllMask, "ai:protein_g", ""} {
		h := estimateWordingFixture(t, mask, true)
		want := "Food target minus consumed"
		if mask != "" {
			want += " · AI estimates included"
		}
		page := estGetPage(t, h, "/today")
		if !strings.Contains(page, ">"+want+"</") {
			t.Errorf("mask %q: missing exact Today detail %q", mask, want)
		}
	}
}

func TestHealthBalanceEstimateCaptionWording(t *testing.T) {
	for _, mask := range []string{zAllMask, "ai:protein_g", ""} {
		h := estimateWordingFixture(t, mask, true)
		want := "Observed, not final"
		if mask != "" {
			want += " · AI estimates included"
		}
		panel := betweenOn(t, "/health", estGetPage(t, h, "/health"), `<div class="bal">`, "</dl>")
		if !strings.Contains(panel, "<p>"+want+"</p>") {
			t.Errorf("mask %q: missing balance caption %q", mask, want)
		}
	}
}

func TestNutritionCalorieCardEstimateNoteWording(t *testing.T) {
	checkNutritionCardEstimateNote(t, "kcal-estimate", "about 200 kcal")
}

func TestNutritionProteinGapCardEstimateNoteWording(t *testing.T) {
	checkNutritionCardEstimateNote(t, "gap-estimate", "about 200 kcal")
}

func checkNutritionCardEstimateNote(t *testing.T, id, kcal string) {
	t.Helper()
	for _, mask := range []string{zAllMask, "ai:protein_g", ""} {
		h := estimateWordingFixture(t, mask, true)
		page := estGetPage(t, h, "/health/nutrition")
		marker := `id="` + id + `"`
		if mask == "" {
			if strings.Contains(page, marker) {
				t.Errorf("owner food unexpectedly has %s", id)
			}
			continue
		}
		want := "Today's food includes AI estimates: 1 item"
		if mask == zAllMask {
			want += ", " + kcal
		}
		if got := betweenOn(t, "/health/nutrition", page, marker, "</p>"); !strings.HasSuffix(html.UnescapeString(got), want) {
			t.Errorf("mask %q: %s text %q does not end with %q", mask, id, got, want)
		}
	}
}

func TestDiaryItemChipNamesAlreadyEstimatedNutrients(t *testing.T) {
	for _, tc := range []struct{ mask, chip string }{
		{zAllMask, "AI estimate"}, {"ai:protein_g", "AI estimate: protein"}, {"", ""},
	} {
		h := estimateWordingFixture(t, tc.mask, true)
		row := betweenOn(t, "/health/nutrition", estGetPage(t, h, "/health/nutrition"), wordingFoodName+"</span>", "<form")
		const chip = `<span class="hv3-chip">`
		if tc.chip == "" {
			if strings.Contains(row, chip) {
				t.Error("owner-only diary row has a chip")
			}
		} else if !strings.Contains(row, chip+tc.chip+"</span>") {
			t.Errorf("mask %q: got %q, want exact chip %q", tc.mask, row, tc.chip)
		}
	}
}

func TestSavedFromPhotosRowNamesAlreadyEstimatedNutrients(t *testing.T) {
	for _, tc := range []struct{ mask, meta string }{
		{zAllMask, "per 100 g · about 200 kcal · My foods, AI estimate"},
		{"ai:protein_g", "per 100 g · 200 kcal · My foods, AI estimate (AI: protein)"},
		{"", "per 100 g · 200 kcal · My foods"},
	} {
		h := estimateWordingFixture(t, tc.mask, false)
		page := estGetPage(t, h, "/health/foods")
		if !strings.Contains(page, wordingFoodName+`</span><span class="hv3-s">`+tc.meta+"</span>") {
			t.Errorf("mask %q: missing exact My foods row metadata %q", tc.mask, tc.meta)
		}
	}
}
