package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
)

// GYST-194 (Q3): the photo review prefills nutrition only from a close name
// match. Fictional values; names shaped like the public databases.

func seedDatabaseFood(t *testing.T, h *Handler, provider, id, name string, kcal float64) {
	t.Helper()
	ds := "fdc-fndds-2024-10-31"
	if provider == "cnf" {
		ds = "cnf-2026"
	}
	_, err := h.Service.Repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{
		Provider: provider, ProviderID: id, Name: name, NormalizedName: strings.ToLower(name), Basis: "per_100g",
		Nutrients: models.Nutrients{Kcal: &kcal, ProteinG: gramsPtr(1)}, DataProvenance: "database", DatasetVersion: ds,
	}, clock.FormatInstant(h.Service.Now()))
	if err != nil {
		t.Fatal(err)
	}
}

// photoMatchFor calls the matcher the review uses for each identified item
// (buildPhotoReview): the analyze route is rate limited, the rule is not.
func photoMatchFor(t *testing.T, h *Handler, item string) *photoMatch {
	t.Helper()
	return h.matchFood(httptest.NewRequest(http.MethodPost, "/health/nutrition/photo", nil), item)
}

func TestPhotoMatchTakesOnlyACloseNameMatch(t *testing.T) {
	h := testHandler(t)
	seedDatabaseFood(t, h, "usda_fdc", "1", "Banana, raw", 89)
	seedDatabaseFood(t, h, "usda_fdc", "2", "Eggnog", 88)
	seedDatabaseFood(t, h, "usda_fdc", "3", "Milk, human", 70)
	seedDatabaseFood(t, h, "usda_fdc", "4", "Milk, whole", 61)
	seedDatabaseFood(t, h, "usda_fdc", "5", "Rice, white, raw", 360)
	seedDatabaseFood(t, h, "usda_fdc", "6", "Rice cake", 380)
	seedDatabaseFood(t, h, "usda_fdc", "7", "Chicken breast, raw", 120)
	seedDatabaseFood(t, h, "usda_fdc", "8", "Chicken, breast, grilled", 165)
	seedDatabaseFood(t, h, "usda_fdc", "9", "Apples, raw", 52)
	seedDatabaseFood(t, h, "usda_fdc", "10", "Pasta, nfs", 150)
	seedDatabaseFood(t, h, "usda_fdc", "11", "Pasta, dry, raw", 370)

	if m := photoMatchFor(t, h, "banana"); m == nil || m.Name != "Banana, raw" || m.Per100.Kcal == nil || *m.Per100.Kcal != 89 {
		t.Fatalf("banana: %+v", m)
	}
	if m := photoMatchFor(t, h, "Bananas"); m == nil || m.Name != "Banana, raw" {
		t.Fatalf("Bananas (plural): %+v", m)
	}
	if m := photoMatchFor(t, h, "apple"); m == nil || m.Name != "Apples, raw" { // plural row, singular word
		t.Fatalf("apple: %+v", m)
	}
	if m := photoMatchFor(t, h, "pasta"); m == nil || m.Name != "Pasta, nfs" { // "nfs" is "not further specified", never the raw row
		t.Fatalf("pasta: %+v", m)
	}
	// The raw rule covers the item as typed too: a vision name that already says ", raw".
	seedDatabaseFood(t, h, "usda_fdc", "12", "Banana, raw", 89)
	if m := photoMatchFor(t, h, "chicken breast, raw"); m != nil {
		t.Errorf("a raw chicken row was offered for a typed raw name: %+v", m)
	}
	if m := photoMatchFor(t, h, "banana, raw"); m == nil || m.Name != "Banana, raw" {
		t.Errorf("a raw-eaten food keeps its raw row: %+v", m)
	}
	// None of these may fill in a food that is not what the photo shows.
	for _, item := range []string{"egg", "milk", "rice", "chicken breast", "white rice", "unknown mystery dish"} {
		if m := photoMatchFor(t, h, item); m != nil {
			t.Errorf("%q got a match: %+v", item, m)
		}
	}
}

// The exact name is looked up directly: it is found even when more than a
// search page of longer, shorter-ranked names sorts before it.
func TestPhotoMatchFindsTheExactNameBeyondAFullSearchPage(t *testing.T) {
	h := testHandler(t)
	for i := 0; i < 30; i++ {
		seedDatabaseFood(t, h, "usda_fdc", fmt.Sprintf("p%d", i), fmt.Sprintf("Kiwi, a%02d", i), 40)
	}
	seedDatabaseFood(t, h, "usda_fdc", "k", "Kiwi, raw", 61)
	if m := photoMatchFor(t, h, "kiwi"); m == nil || m.Name != "Kiwi, raw" {
		t.Fatalf("%+v", m)
	}
}

// Of equal names, the better source wins; a row with no usable nutrients or no
// gram weight is skipped for the next candidate.
func TestPhotoMatchPrefersTheBetterSourceAndSkipsUnusableRows(t *testing.T) {
	h := testHandler(t)
	seedDatabaseFood(t, h, "cnf", "c1", "Pear, raw", 57)
	seedDatabaseFood(t, h, "usda_fdc", "u1", "Pear, raw", 58)
	if m := photoMatchFor(t, h, "pear"); m == nil || m.Per100.Kcal == nil || *m.Per100.Kcal != 57 {
		t.Fatalf("CNF outranks FNDDS: %+v", m)
	}
	// An exact row with nothing to prefill falls through to the next name.
	_, err := h.Service.Repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{
		Provider: "usda_fdc", ProviderID: "e1", Name: "Plum", NormalizedName: "plum", Basis: "per_100g", DataProvenance: "database", DatasetVersion: "fdc-sr-legacy-2018-04",
	}, clock.FormatInstant(h.Service.Now()))
	if err != nil {
		t.Fatal(err)
	}
	seedDatabaseFood(t, h, "usda_fdc", "e2", "Plum, raw", 46)
	if m := photoMatchFor(t, h, "plum"); m == nil || m.Name != "Plum, raw" {
		t.Fatalf("%+v", m)
	}
}

func TestMatchNames(t *testing.T) {
	for in, want := range map[string]string{
		"banana":         "banana|bananas|banana, nfs|bananas, nfs|banana, raw|bananas, raw",
		"Strawberries":   "strawberries|strawberry|strawberries, nfs|strawberry, nfs|strawberries, raw|strawberry, raw",
		"tomatoes":       "tomatoes|tomato|tomatoes, nfs|tomato, nfs|tomatoes, raw|tomato, raw",
		"rice":           "rice|rices|rice, nfs|rices, nfs",
		"chicken breast": "chicken breast|chicken breasts|chicken breast, nfs|chicken breasts, nfs",
		"  ":             "",
	} {
		if got := strings.Join(matchNames(in), "|"); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The diary search names the source of a database food in text.
func TestDiarySearchNamesTheSource(t *testing.T) {
	h := testHandler(t)
	seedDatabaseFood(t, h, "usda_fdc", "1", "Zqx test fruit", 50)
	seedDatabaseFood(t, h, "cnf", "2", "Zqx test bread", 250)
	itemsAddFood(t, h, "Zqx my soup", gramsPtr(100))
	page, _, _ := itemsSearch(t, h, "zqx")
	for _, want := range []string{"per 100 g · 50 kcal · USDA", "per 100 g · 250 kcal · Canadian Nutrient File"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "1 bowl · 100 kcal · ") || strings.Contains(page, "Health Canada") {
		t.Error("My foods must carry no source mark, and CNF reads Canadian Nutrient File")
	}
}
