package models

import (
	"math"
	"strings"
)

// Food diary (Issue #207). All nutrient values are nullable: nil means
// "not recorded", never zero.

// Intake sources for one day. Exactly one is counted; they are never summed.
const (
	IntakeSourceGYST        = "gyst"
	IntakeSourceAppleHealth = "apple_health"
	IntakeSourceNone        = "none"
)

// NutritionProvenanceAIEstimate marks item nutrition the photo AI estimated.
const NutritionProvenanceAIEstimate = "ai_estimate"

// Nutrients is one set of the five tracked nutrients.
type Nutrients struct {
	Kcal     *float64 `json:"kcal"`
	ProteinG *float64 `json:"protein_g"`
	CarbsG   *float64 `json:"carbs_g"`
	FatG     *float64 `json:"fat_g"`
	FiberG   *float64 `json:"fiber_g"`
}

// Any reports whether at least one nutrient is recorded.
func (n Nutrients) Any() bool {
	return n.Kcal != nil || n.ProteinG != nil || n.CarbsG != nil || n.FatG != nil || n.FiberG != nil
}

// NutrientGaps counts, per nutrient, the live items whose value is NULL. A
// non-zero count means the matching sum is partial.
type NutrientGaps struct {
	Kcal     int `json:"kcal"`
	ProteinG int `json:"protein_g"`
	CarbsG   int `json:"carbs_g"`
	FatG     int `json:"fat_g"`
	FiberG   int `json:"fiber_g"`
}

// NutritionDayTotals is the sum of the live items of one local day. A sum is
// nil when no live item has that nutrient.
type NutritionDayTotals struct {
	Date      string          `json:"date"`
	Items     int             `json:"items"`
	Sum       Nutrients       `json:"sum"`
	Gaps      NutrientGaps    `json:"gaps"`
	Estimated EstimatedIntake `json:"estimated"`
}

// EstimatedIntake is the part of a GYST day's total that comes from AI macro
// estimates (GYST-180). The rule is per value (EstimateHolds): a saved value
// counts while it still equals the AI's estimate scaled to the saved grams and
// rounded to 0.1, so a partly edited item still counts for the values left as
// estimated. Items counts every live item with at least one still-estimated
// value; Kcal and ProteinG sum only the values that still are, and are nil when
// none is. It is a subset of Counted, never added to it, and the single source
// every screen, the Coach and the Secretary label from.
type EstimatedIntake struct {
	Items    int      `json:"items"`
	Kcal     *float64 `json:"kcal"`
	ProteinG *float64 `json:"protein_g"`
	// Macros is true when at least one counted item still has an AI protein,
	// carbs or fat value. Read-side flag for the macros notes (GYST-332).
	Macros bool `json:"macros"`
	// CarbsG and FatG say which macros are still estimated, so the Coach note
	// names only those (GYST-334). Protein is ProteinG != nil.
	CarbsG bool `json:"carbs_g"`
	FatG   bool `json:"fat_g"`
}

// DayIntake is the one counted intake of a local day. Source says where
// Counted came from. When Source is gyst, Reference holds the synced Apple
// Health values (shown, not counted). Snapshot is the day's synced row, which
// also carries steps and energy.
type DayIntake struct {
	Date      string               `json:"date"`
	Source    string               `json:"source"`
	Resolved  bool                 `json:"resolved"` // a source supplied values
	Counted   Nutrients            `json:"counted"`
	Missing   NutrientGaps         `json:"missing"`
	Items     int                  `json:"items"`
	Reference *Nutrients           `json:"reference"`
	Snapshot  *DailyHealthSnapshot `json:"snapshot"`
	// Estimated is the AI-estimated share of Counted (GYST days only; an Apple
	// Health or empty day has none).
	Estimated EstimatedIntake `json:"estimated"`
}

// NutritionFood is one immutable catalogue row. Values are per 100 g when
// Basis is per_100g and per serving when it is per_serving.
type NutritionFood struct {
	ID             int64    `json:"id"`
	Provider       string   `json:"provider"`
	ProviderID     string   `json:"provider_id"`
	Version        int64    `json:"version"`
	Name           string   `json:"name"`
	Brand          string   `json:"brand"`
	NormalizedName string   `json:"normalized_name"`
	Basis          string   `json:"basis"`
	ServingLabel   string   `json:"serving_label"`
	ServingGrams   *float64 `json:"serving_grams"`
	Nutrients
	DataProvenance string `json:"data_provenance"`
	DatasetVersion string `json:"dataset_version"`
	CreatedAt      string `json:"created_at"`
	SupersededAt   string `json:"superseded_at"`
	ArchivedAt     string `json:"archived_at"`
	// FoodGroup is the group the dataset published the food under ("fdc:Sweets",
	// "cnf:19"). The importer sets it; it is stored in nutrition_food_groups,
	// beside the row, not in it (GYST-243), so it never makes a new version.
	FoodGroup string `json:"-"`
}

// DiaryItem is one logged food with its snapshot nutrients.
type DiaryItem struct {
	ID                  int64    `json:"id"`
	MealID              int64    `json:"meal_id"`
	MealSlot            string   `json:"meal_slot"`
	LocalDate           string   `json:"local_date"`
	FoodID              *int64   `json:"food_id"`
	FoodVersion         *int64   `json:"food_version"`
	Name                string   `json:"name"`
	Unit                string   `json:"unit"`
	Amount              float64  `json:"amount"`
	Grams               *float64 `json:"grams"`
	QuantityProvenance  string   `json:"quantity_provenance"`
	NutritionProvenance string   `json:"nutrition_provenance"`
	Nutrients
	CreatedAt  string `json:"created_at"`
	ArchivedAt string `json:"archived_at"`
	// AIEstGrams is the camera's estimate beside the confirmed Grams (#211).
	AIEstGrams *float64 `json:"ai_est_grams"`
	// AIEst* are the AI's own nutrient figures at its estimated grams (GYST-179);
	// nil when the AI gave none, never 0.
	AIEstKcal     *float64  `json:"ai_est_kcal"`
	AIEstProteinG *float64  `json:"ai_est_protein_g"`
	AIEstCarbsG   *float64  `json:"ai_est_carbs_g"`
	AIEstFatG     *float64  `json:"ai_est_fat_g"`
	CreatedVia    string    `json:"created_via"`
	Link          *FoodLink `json:"-"`
	// AIKept is the decision stored at confirmation (GYST-195); never serialised.
	AIKept AIKept `json:"-"`
}

// AIAccuracyStat is the gap between the AI estimate and the saved value of one
// measure over the items of a week that have both. Bias and MAE are nil, not 0,
// when no item has both (NULL is not zero).
type AIAccuracyStat struct {
	Paired int      `json:"paired"`
	Bias   *float64 `json:"bias"` // mean of saved - estimate
	MAE    *float64 `json:"mae"`  // mean of |saved - estimate|
}

// AIAccuracyWeek is one Monday-start week of camera items (GYST-179).
type AIAccuracyWeek struct {
	WeekStart string         `json:"week_start"`
	Items     int            `json:"items"`
	Grams     AIAccuracyStat `json:"grams"`
	Kcal      AIAccuracyStat `json:"kcal"`
	ProteinG  AIAccuracyStat `json:"protein_g"`
	CarbsG    AIAccuracyStat `json:"carbs_g"`
	FatG      AIAccuracyStat `json:"fat_g"`
}

// NewDiaryItem is the input for logging one food into a new meal.
type NewDiaryItem struct {
	IdempotencyKey     string
	MealSlot           string
	CreatedVia         string
	FoodID             int64 // the catalogue row to log (a specific version)
	HealthFoodID       int64 // a My foods row to log instead; mirrored into the catalogue by the write itself
	Unit               string
	Amount             float64
	QuantityProvenance string
}

// AIKept is, per value, what the camera confirm decided (GYST-195): 1 the
// value is still the AI's figure, 0 the owner typed another. nil is "not
// decided" (every old row, linked row, skipped field or unknown script) and
// means the old rule applies.
type AIKept struct{ Kcal, ProteinG, CarbsG, FatG *int64 }

// holds applies one stored decision. It returns (answer, decided).
func keptHolds(kept *int64, provenance string, present bool) (bool, bool) {
	switch {
	case kept == nil:
		return false, false
	case *kept == 1:
		return present, true
	case *kept == 0 && provenance == "user":
		return false, true
	}
	// 0 on an ai_estimate row, or any out-of-range value, never removes or
	// creates a label: fall back to the rule.
	return false, false
}

// EstimatedValues says which of an item's four AI-estimable values are still
// the AI's (GYST-180).
type EstimatedValues struct{ Kcal, ProteinG, CarbsG, FatG bool }

// Any reports whether at least one value is still an estimate.
func (e EstimatedValues) Any() bool { return e.Kcal || e.ProteinG || e.CarbsG || e.FatG }

// EstimateHolds is the ONE rule for "this saved value is still the AI's
// estimate": it equals the estimate scaled to the saved grams and rounded to
// 0.1, in the order of services.CameraScale and food-camera-math.js (v*g/base,
// then round). A decision stored at confirmation (AIKept) comes first, see
// ItemEstimated; this rule decides every value without one. The day totals, the diary rows and the Coach all classify
// through it, so a value never counts in one place and not in another.
func EstimateHolds(saved, est *float64, grams, estGrams float64) bool {
	if saved == nil || est == nil || !(grams > 0) || !(estGrams > 0) {
		return false
	}
	return math.Abs(*saved-math.Round(*est*grams/estGrams*10)/10) <= 1e-9
}

// ItemEstimated classifies one live item. Only items saved from a photo review
// with the AI's numbers kept (provenance ai_estimate, or user after an edit)
// can hold estimates; a database or label item never does. A stored decision
// (kept) wins over EstimateHolds because the stored grams are rounded to 0.1 and
// a typed value can then equal the rescaled estimate by chance, which the owner
// still typed (GYST-195). This is the one reader of the four ai_kept_* columns.
func ItemEstimated(provenance string, grams, estGrams *float64, saved, est Nutrients, link *FoodLink, kept AIKept) EstimatedValues {
	if link != nil { // a linked row is decided by its food alone (GYST-236 B5)
		return FoodEstimated(link.Provenance, link.Mask, saved)
	}
	if (provenance != NutritionProvenanceAIEstimate && provenance != "user") || grams == nil || estGrams == nil {
		return EstimatedValues{}
	}
	if !(*grams > 0) || !(*estGrams > 0) {
		return EstimatedValues{}
	}
	one := func(k *int64, sv, ev *float64) bool {
		if v, decided := keptHolds(k, provenance, sv != nil); decided {
			return v
		}
		return EstimateHolds(sv, ev, *grams, *estGrams)
	}
	return EstimatedValues{
		Kcal:     one(kept.Kcal, saved.Kcal, est.Kcal),
		ProteinG: one(kept.ProteinG, saved.ProteinG, est.ProteinG),
		CarbsG:   one(kept.CarbsG, saved.CarbsG, est.CarbsG),
		FatG:     one(kept.FatG, saved.FatG, est.FatG),
	}
}

// Estimated classifies a diary item the same way the day total does.
func (it DiaryItem) Estimated() EstimatedValues {
	return ItemEstimated(it.NutritionProvenance, it.Grams, it.AIEstGrams,
		Nutrients{Kcal: it.Kcal, ProteinG: it.ProteinG, CarbsG: it.CarbsG, FatG: it.FatG},
		Nutrients{Kcal: it.AIEstKcal, ProteinG: it.AIEstProteinG, CarbsG: it.AIEstCarbsG, FatG: it.AIEstFatG}, it.Link, it.AIKept)
}

// SavedFoodPrefix starts the provider_id of a food saved from a photo review.
const SavedFoodPrefix = "photo:"

// SavedFood: the owner's own catalogue row, saved from a review.
func (f NutritionFood) SavedFood() bool {
	return f.Provider == "user" && strings.HasPrefix(f.ProviderID, SavedFoodPrefix)
}

// Estimated says which values of the row are still the AI's.
func (f NutritionFood) Estimated() EstimatedValues {
	return FoodEstimated(f.DataProvenance, f.DatasetVersion, f.Nutrients)
}

// FoodLink is what the reader needs of the food a diary item points at.
type FoodLink struct{ Provenance, Mask string }

// FoodAIMask is the one writer of the mask kept in dataset_version.
func FoodAIMask(e EstimatedValues) string {
	var parts []string
	for _, p := range []struct {
		on   bool
		name string
	}{{e.Kcal, "kcal"}, {e.ProteinG, "protein_g"}, {e.CarbsG, "carbs_g"}, {e.FatG, "fat_g"}} {
		if p.on {
			parts = append(parts, p.name)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "ai:" + strings.Join(parts, ",")
}

var foodAIMasks = func() map[string]EstimatedValues {
	m := map[string]EstimatedValues{}
	for i := 1; i < 16; i++ {
		e := EstimatedValues{i&1 != 0, i&2 != 0, i&4 != 0, i&8 != 0}
		m[FoodAIMask(e)] = e
	}
	return m
}()

// FoodEstimated is the one parser: only the writer's own 15 forms narrow the
// label; anything else on an ai_estimate row labels every present value.
func FoodEstimated(provenance, mask string, v Nutrients) EstimatedValues {
	if provenance != NutritionProvenanceAIEstimate {
		return EstimatedValues{}
	}
	e, ok := foodAIMasks[mask]
	if !ok {
		e = EstimatedValues{true, true, true, true}
	}
	return EstimatedValues{e.Kcal && v.Kcal != nil, e.ProteinG && v.ProteinG != nil, e.CarbsG && v.CarbsG != nil, e.FatG && v.FatG != nil}
}
