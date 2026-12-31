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

// Each note shows only when its own value includes an AI amount (GYST-332).
func TestTodayFoodRemainingEstimateWording(t *testing.T) {
	for _, tc := range []struct {
		mask string
		ai   bool
	}{{zAllMask, true}, {"ai:kcal", true}, {"ai:protein_g", false}, {"", false}} {
		h := estimateWordingFixture(t, tc.mask, true)
		want := "Food target minus consumed"
		if tc.ai {
			want += " · AI estimates included"
		}
		page := estGetPage(t, h, "/today")
		if !strings.Contains(page, ">"+want+"</") {
			t.Errorf("mask %q: missing exact Today detail %q", tc.mask, want)
		}
		if !tc.ai && strings.Contains(page, "AI estimates included") {
			t.Errorf("mask %q: /today has AI wording on a value with no AI amount", tc.mask)
		}
	}
}

func TestHealthBalanceEstimateCaptionWording(t *testing.T) {
	for _, tc := range []struct {
		mask string
		ai   bool
	}{{zAllMask, true}, {"ai:kcal", true}, {"ai:protein_g", false}, {"", false}} {
		h := estimateWordingFixture(t, tc.mask, true)
		want := "Observed, not final"
		if tc.ai {
			want += " · AI estimates included"
		}
		page := estGetPage(t, h, "/health")
		panel := betweenOn(t, "/health", page, `<div class="bal">`, "</dl>")
		if !strings.Contains(panel, "<p>"+want+"</p>") {
			t.Errorf("mask %q: missing balance caption %q", tc.mask, want)
		}
		eaten := betweenOn(t, "/health", page, `<div class="eaten">`, "</div>")
		if got := strings.Contains(eaten, "Includes AI estimates"); got != tc.ai {
			t.Errorf("mask %q: Eaten note present = %v, want %v", tc.mask, got, tc.ai)
		}
	}
}

// The macros notes follow the macro values, not the calories.
func TestMacroEstimateNoteFollowsMacroValues(t *testing.T) {
	for _, tc := range []struct {
		mask   string
		macros bool
		kcal   bool
	}{{zAllMask, true, true}, {"ai:protein_g", true, false}, {"ai:kcal", false, true}, {"", false, false}} {
		h := estimateWordingFixture(t, tc.mask, true)
		nut := estGetPage(t, h, "/health/nutrition")
		if got := strings.Contains(nut, `id="macro-estimate"`); got != tc.macros {
			t.Errorf("mask %q: Nutrition macro-estimate = %v, want %v", tc.mask, got, tc.macros)
		}
		if got := strings.Contains(nut, `id="kcal-estimate"`); got != tc.kcal {
			t.Errorf("mask %q: Nutrition kcal-estimate = %v, want %v", tc.mask, got, tc.kcal)
		}
		hp := estGetPage(t, h, "/health")
		section := betweenOn(t, "/health", hp, `aria-labelledby="macros-title"`, "</section>")
		if got := strings.Contains(section, "Includes AI estimates"); got != tc.macros {
			t.Errorf("mask %q: Health Macros note = %v, want %v", tc.mask, got, tc.macros)
		}
	}
}

func TestNutritionCalorieCardEstimateNoteWording(t *testing.T) {
	checkNutritionCardEstimateNote(t, "kcal-estimate", func(mask string) (bool, string) {
		// ai:kcal estimates the calories, so the Calories card is labelled for it too (GYST-332).
		return mask == zAllMask || mask == "ai:kcal", "Today's food includes AI estimates: 1 item, about 200 kcal"
	})
}

func TestNutritionProteinGapCardEstimateNoteWording(t *testing.T) {
	checkNutritionCardEstimateNote(t, "gap-estimate", func(mask string) (bool, string) {
		if mask == zAllMask {
			return true, "Today's food includes AI estimates: 1 item, about 200 kcal"
		}
		return mask == "ai:protein_g", "Today's food includes AI estimates: 1 item"
	})
}

func checkNutritionCardEstimateNote(t *testing.T, id string, want func(mask string) (bool, string)) {
	t.Helper()
	for _, mask := range []string{zAllMask, "ai:protein_g", "ai:kcal", ""} {
		h := estimateWordingFixture(t, mask, true)
		page := estGetPage(t, h, "/health/nutrition")
		marker := `id="` + id + `"`
		shown, text := want(mask)
		if !shown {
			if strings.Contains(page, marker) {
				t.Errorf("mask %q: unexpected %s", mask, id)
			}
			continue
		}
		if got := betweenOn(t, "/health/nutrition", page, marker, "</p>"); !strings.HasSuffix(html.UnescapeString(got), text) {
			t.Errorf("mask %q: %s text %q does not end with %q", mask, id, got, text)
		}
	}
}

// GYST-332 c2: the day brief carries AI amounts per value for all three foods.
func TestDayBriefEstimateFieldsPerFood(t *testing.T) {
	for _, tc := range []struct {
		mask          string
		items         int
		kcal, protein string
	}{{zAllMask, 1, "200", "10"}, {"ai:protein_g", 1, "", "10"}, {"", 0, "", ""}} {
		h := estimateWordingFixture(t, tc.mask, true)
		b, err := briefOf(t, h).BriefHealth()
		if err != nil {
			t.Fatal(err)
		}
		if tc.items == 0 {
			if b.FoodAIEstimatedItems != nil || b.FoodAIEstimatedKcal != nil || b.FoodAIEstimatedProteinG != nil {
				t.Errorf("mask %q: owner food has AI fields %v %v %v", tc.mask, b.FoodAIEstimatedItems, b.FoodAIEstimatedKcal, b.FoodAIEstimatedProteinG)
			}
			continue
		}
		if b.FoodAIEstimatedItems == nil || *b.FoodAIEstimatedItems != tc.items {
			t.Errorf("mask %q: items %v", tc.mask, b.FoodAIEstimatedItems)
		}
		if (tc.kcal == "") != (b.FoodAIEstimatedKcal == nil) || (tc.kcal != "" && *b.FoodAIEstimatedKcal != tc.kcal) {
			t.Errorf("mask %q: kcal %v, want %q", tc.mask, b.FoodAIEstimatedKcal, tc.kcal)
		}
		if b.FoodAIEstimatedProteinG == nil || *b.FoodAIEstimatedProteinG != tc.protein {
			t.Errorf("mask %q: protein %v, want %q", tc.mask, b.FoodAIEstimatedProteinG, tc.protein)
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

// GYST-357: the Macros tiles label only the macro whose own value is AI; a
// protein-only AI food leaves carbs and fat bare, an owner-typed food nothing.
func TestMacroTilesLabelOnlyAIMacros(t *testing.T) {
	const tag = "(AI estimate)"
	for _, tc := range []struct {
		mask                string
		protein, carbs, fat bool
	}{{zAllMask, true, true, true}, {"ai:protein_g", true, false, false}, {"ai:kcal", false, false, false}, {"", false, false, false}} {
		h := estimateWordingFixture(t, tc.mask, true)
		nut := estGetPage(t, h, "/health/nutrition")
		hp := estGetPage(t, h, "/health")
		for _, pg := range []struct{ name, page string }{
			{"/health/nutrition", betweenOn(t, "/health/nutrition", nut, `class="hv3-grid4"`, "</section>")},
			{"/health", betweenOn(t, "/health", hp, `aria-labelledby="macros-title"`, "</section>")},
		} {
			for _, m := range []struct {
				label string
				want  bool
			}{{"Protein", tc.protein}, {"Carbs", tc.carbs}, {"Fat", tc.fat}} {
				i := strings.Index(pg.page, ">"+m.label)
				if i < 0 {
					t.Fatalf("%s mask %q: no %s tile", pg.name, tc.mask, m.label)
				}
				tile := pg.page[i : i+1+len(m.label)+len(" <small>"+tag+"</small>")]
				if got := strings.Contains(tile, tag); got != m.want {
					t.Errorf("%s mask %q: %s labelled = %v, want %v", pg.name, tc.mask, m.label, got, m.want)
				}
			}
		}
	}
}
