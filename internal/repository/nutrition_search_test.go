package repository

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-194 search tests. Names are invented but shaped like the real databases.

const searchAt = "2026-11-25T10:00:00.000000000Z"

type seedFood struct {
	provider, id, name, dataset string
	basis                       string
	grams                       *float64
	kcal                        *float64
}

func seed(t *testing.T, r *Repository, foods ...seedFood) {
	t.Helper()
	for _, s := range foods {
		basis := s.basis
		if basis == "" {
			basis = "per_100g"
		}
		kcal := s.kcal
		if kcal == nil {
			kcal = f64(100)
		}
		_, err := r.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{
			Provider: s.provider, ProviderID: s.id, Name: s.name, NormalizedName: strings.Join(strings.Fields(strings.ToLower(s.name)), " "),
			Basis: basis, ServingGrams: s.grams, Nutrients: models.Nutrients{Kcal: kcal}, DataProvenance: "database", DatasetVersion: s.dataset,
		}, searchAt)
		if err != nil {
			t.Fatal(err)
		}
	}
}

const (
	dsFoundation = "fdc-foundation-2026-10-29"
	dsFNDDS      = "fdc-fndds-2024-10-31"
	dsSR         = "fdc-sr-legacy-2018-04"
	dsCNF        = "cnf-2026"
)

func names(foods []models.NutritionFood) []string {
	out := make([]string, len(foods))
	for i, f := range foods {
		out[i] = f.Name
	}
	return out
}

func search(t *testing.T, r *Repository, q string, limit int) []string {
	t.Helper()
	foods, err := r.SearchNutritionFoods(q, limit)
	if err != nil {
		t.Fatal(err)
	}
	return names(foods)
}

func TestSearchRanksWordMatchBeforeLongerWords(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "1", name: "Eggnog, test", dataset: dsFoundation},
		seedFood{provider: "usda_fdc", id: "2", name: "Eggnog", dataset: dsFoundation},
		seedFood{provider: "usda_fdc", id: "3", name: "Egg, test whole", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "4", name: "Eggs, test scrambled", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "5", name: "Eggplant dip", dataset: dsFoundation},
		seedFood{provider: "usda_fdc", id: "6", name: "Test egg roll", dataset: dsFoundation},
		seedFood{provider: "usda_fdc", id: "7", name: "Egg", dataset: dsSR},
	)
	got := search(t, r, "egg", 20)
	want := []string{"Egg", "Egg, test whole", "Eggs, test scrambled", "Eggnog", "Eggnog, test", "Eggplant dip", "Test egg roll"}
	// Tiers: exact; "egg" or "eggs" as the first word; other prefixes (source preference, shorter first); a later word.
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestSearchSourcePreferenceWithinATier(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "1", name: "Test oat, a", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "2", name: "Test oat, b", dataset: dsFNDDS},
		seedFood{provider: "cnf", id: "3", name: "Test oat, c", dataset: dsCNF},
		seedFood{provider: "usda_fdc", id: "4", name: "Test oat, d", dataset: dsFoundation},
	)
	if got := search(t, r, "test oat", 20); fmt.Sprint(got) != fmt.Sprint([]string{"Test oat, d", "Test oat, c", "Test oat, b", "Test oat, a"}) {
		t.Fatalf("%q", got)
	}
}

func TestSearchFindsNamesWrittenWithSpacesOrHyphens(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "1", name: "Candies, TESTKAT Wafer Bar", dataset: dsSR}, // control: no spaces in the brand
		seedFood{provider: "usda_fdc", id: "2", name: "Candies, KIT KAT Wafer Bar", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "3", name: "Test-bar o'brien", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "4", name: "Chicken, breast", dataset: dsSR},
	)
	for q, want := range map[string]string{
		"kitkat":   "Candies, KIT KAT Wafer Bar",
		"kit kat":  "Candies, KIT KAT Wafer Bar",
		"testbar":  "Test-bar o'brien",
		"obrien":   "Test-bar o'brien",
		"test bar": "Test-bar o'brien",
	} {
		if got := search(t, r, q, 20); len(got) == 0 || got[0] != want {
			t.Errorf("%q: %q, want %q first", q, got, want)
		}
	}
	// Commas stay: "chicken breast" must not find "Chicken, breast".
	if got := search(t, r, "chickenbreast", 20); len(got) != 0 {
		t.Errorf("chickenbreast: %q", got)
	}
	// Names that match only with spaces ignored rank last.
	seed(t, r, seedFood{provider: "usda_fdc", id: "5", name: "Zzz kit kat copy", dataset: dsFoundation}, seedFood{provider: "usda_fdc", id: "6", name: "Zzz tkitkat plain", dataset: dsFoundation})
	if got := search(t, r, "kitkat", 20); got[0] != "Zzz tkitkat plain" {
		t.Errorf("a plain substring should come before a spaces-ignored match: %q", got)
	}
}

func TestSearchLikeWildcardsAreLiteral(t *testing.T) {
	r := testRepository(t)
	seed(t, r, seedFood{provider: "usda_fdc", id: "1", name: "Test 50% juice", dataset: dsSR}, seedFood{provider: "usda_fdc", id: "2", name: "Test other", dataset: dsSR})
	for _, q := range []string{"%", "_", "50%", `\`} {
		got := search(t, r, q, 20)
		if q == "50%" && len(got) != 1 || q != "50%" && len(got) > 1 {
			t.Errorf("%q matched %q", q, got)
		}
	}
}

// Same normalized name from two sources shows once, with the preferred source.
func TestSearchCollapsesIdenticalNamesBeforeTheLimit(t *testing.T) {
	r := testRepository(t)
	for i := 0; i < 25; i++ {
		n := fmt.Sprintf("Dup food %02d, raw", i)
		seed(t, r,
			seedFood{provider: "cnf", id: fmt.Sprintf("c%d", i), name: n, dataset: dsCNF},
			seedFood{provider: "usda_fdc", id: fmt.Sprintf("f%d", i), name: n, dataset: dsFNDDS},
			seedFood{provider: "usda_fdc", id: fmt.Sprintf("s%d", i), name: strings.ToUpper(n), dataset: dsSR}) // same after normalizing? upper-case differs only in case
	}
	got, err := r.SearchNutritionFoods("dup food", 20)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range got {
		if seen[f.NormalizedName] {
			t.Fatalf("%q twice", f.NormalizedName)
		}
		seen[f.NormalizedName] = true
		if f.Provider != "cnf" { // CNF outranks FNDDS and SR Legacy
			t.Errorf("%s from %s", f.Name, f.Provider)
		}
	}
	if len(got) != 20 {
		t.Fatalf("%d rows: the limit counts after the collapse", len(got))
	}
}

// Dedup happens after the gram-scalable filter: a preferred copy that cannot be
// scaled must not hide the one that can.
func TestGramScalableDedupAppliesAfterTheFilter(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "1", name: "Test pudding", dataset: dsFoundation, basis: "per_serving"}, // no gram weight
		seedFood{provider: "usda_fdc", id: "2", name: "Test pudding", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "3", name: "Test jelly", dataset: dsFoundation, basis: "per_serving", grams: f64(30)},
		seedFood{provider: "user", id: "health_food:9", name: "Test mirror", dataset: ""},
	)
	got, err := r.SearchGramScalableFoods("test", 20)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(names(got)) != "[Test jelly Test pudding]" || got[1].ProviderID != "2" {
		t.Fatalf("%v %+v", names(got), got)
	}
	// The plain search keeps both rows' content but shows the name once, from the preferred source.
	plain, _ := r.SearchNutritionFoods("test pudding", 20)
	if len(plain) != 1 || plain[0].ProviderID != "1" {
		t.Fatalf("%+v", plain)
	}
}

// My foods and their catalogue mirrors are not collapsed into a database row.
func TestSearchKeepsMyFoodsBesideDatabaseRows(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "1", name: "Test shake", dataset: dsFoundation},
		seedFood{provider: "user", id: "health_food:1", name: "Test shake", dataset: "", basis: "per_serving"},
	)
	got, _ := r.SearchNutritionFoods("test shake", 20)
	if len(got) != 2 || got[0].Provider != "user" {
		t.Fatalf("%+v", names(got))
	}
}

func TestSearchSkipsSupersededAndArchivedRows(t *testing.T) {
	r := testRepository(t)
	seed(t, r, seedFood{provider: "usda_fdc", id: "1", name: "Test old", dataset: dsSR}, seedFood{provider: "usda_fdc", id: "2", name: "Test archived", dataset: dsSR})
	r.db.Exec(`UPDATE nutrition_foods SET archived_at = ? WHERE provider_id = '2'`, searchAt)
	seed(t, r, seedFood{provider: "usda_fdc", id: "1", name: "Test old", dataset: dsFNDDS}) // supersedes
	got, _ := r.SearchNutritionFoods("test", 20)
	if len(got) != 1 || got[0].DatasetVersion != dsFNDDS {
		t.Fatalf("%+v", got)
	}
}

func TestGramScalableFoodsByNameIsExactAndBestSourceFirst(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "1", name: "Test fruit, raw", dataset: dsSR},
		seedFood{provider: "cnf", id: "2", name: "Test fruit, raw", dataset: dsCNF},
		seedFood{provider: "usda_fdc", id: "3", name: "Test fruit, raw, extra", dataset: dsFoundation},
	)
	got, err := r.GramScalableFoodsByName([]string{"test fruit, raw", "nothing"})
	if err != nil || len(got) != 2 || got[0].Provider != "cnf" || got[1].Provider != "usda_fdc" {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ := r.GramScalableFoodsByName(nil); got != nil {
		t.Fatal("no names, no rows")
	}
}

// Review finding: a query of only separators compacts to "" and must not run
// LIKE '%%', which matches every food.
func TestSearchOfOnlySeparatorsReturnsOnlyLiteralMatches(t *testing.T) {
	r := testRepository(t)
	seed(t, r, seedFood{provider: "usda_fdc", id: "1", name: "Test one", dataset: dsSR}, seedFood{provider: "usda_fdc", id: "2", name: "Test two", dataset: dsSR},
		seedFood{provider: "usda_fdc", id: "3", name: "Test-three", dataset: dsSR})
	for _, q := range []string{"-", "'", " - "} {
		got := search(t, r, strings.Join(strings.Fields(q), " "), 20)
		if len(got) > 1 {
			t.Errorf("%q matched %q", q, got)
		}
	}
	if got := search(t, r, "-", 20); fmt.Sprint(got) != "[Test-three]" {
		t.Fatalf("%q", got)
	}
}

func TestSearchRanksShorterCatalogueNamesWithinTier(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "stuffed", name: "Chicken breast, test stuffed product", dataset: dsFoundation},
		seedFood{provider: "cnf", id: "raw", name: "Chicken breast, plain, raw", dataset: dsCNF},
		seedFood{provider: "usda_fdc", id: "dry", name: "Chicken breast, plain, dry", dataset: dsSR},
		seedFood{provider: "cnf", id: "z", name: "Chicken breast, plain, zzz", dataset: dsCNF},
		seedFood{provider: "cnf", id: "a", name: "Chicken breast, plain, aaa", dataset: dsCNF},
		seedFood{provider: "usda_fdc", id: "older", name: "Chicken breast, plain (older numbers)", dataset: dsFoundation},
	)
	want := []string{
		"Chicken breast, plain, aaa",
		"Chicken breast, plain, raw",
		"Chicken breast, plain, zzz",
		"Chicken breast, plain, dry",
		"Chicken breast, test stuffed product",
		"Chicken breast, plain (older numbers)",
	}
	for _, entry := range []struct {
		name string
		find func(string, int) ([]models.NutritionFood, error)
	}{
		{"search", r.SearchNutritionFoods},
		{"gram-scalable search", r.SearchGramScalableFoods},
	} {
		for _, limit := range []int{5, 20} {
			got, err := entry.find("chicken breast", limit)
			if err != nil {
				t.Fatal(err)
			}
			if expected := want[:min(limit, len(want))]; fmt.Sprint(names(got)) != fmt.Sprint(expected) {
				t.Errorf("%s limit %d: got %q, want %q", entry.name, limit, names(got), expected)
			}
		}
	}

	// Both superseded sort proposals put the stuffed row first in this
	// fixture. Check that the fixture distinguishes them from the new order.
	query := nutritionSearchSQL(false, false)
	start, end := strings.LastIndex(query, "\n ORDER BY "), strings.LastIndex(query, "\n LIMIT ")
	for _, mutant := range []struct{ name, order string }{
		{"old source-first", "tier, src, length(normalized_name), name, id"},
		{"comma count first", "tier, length(normalized_name) - length(replace(normalized_name, ',', '')), length(normalized_name), src, name, id"},
	} {
		rows, err := r.db.Query(query[:start]+"\n ORDER BY "+mutant.order+query[end:], "chicken breast", "chickenbreast", "chicken breast", 20)
		if err != nil {
			t.Fatal(err)
		}
		foods, err := scanNutritionFoods(rows)
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(foods) == 0 || foods[0].ProviderID != "stuffed" {
			t.Errorf("%s mutant did not expose the old stuffed-first result: %q", mutant.name, names(foods))
		}
	}
}

func TestSearchIgnoresOnlyUSDAProgrammeNoteInRanking(t *testing.T) {
	r := testRepository(t)
	const apple = "Apples, raw, with skin (Includes foods for USDA's Food Distribution Program)"
	seed(t, r,
		seedFood{provider: "cnf", id: "fuji", name: "Apples, raw, fuji, with skin", dataset: dsCNF},
		seedFood{provider: "usda_fdc", id: "apple", name: apple, dataset: dsSR},
	)
	foods, err := r.SearchNutritionFoods("apple", 20)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{apple, "Apples, raw, fuji, with skin"}; fmt.Sprint(names(foods)) != fmt.Sprint(want) {
		t.Fatalf("got %q, want %q", names(foods), want)
	}
	if persisted, err := r.GetNutritionFood(foods[0].ID); err != nil || persisted.Name != apple {
		t.Fatalf("stored name = %q, error %v", persisted.Name, err)
	}
}

func TestSearchKeepsSavedFoodGroupsAheadOfLength(t *testing.T) {
	r := testRepository(t)
	owner := seedSaved(t, r, "photo:owner", "Test pie, very long owner name", "user", "", savedNut(1, 1, 1, 1))
	second := seedSaved(t, r, "photo:second", owner.Name, "user", "", savedNut(1, 1, 1, 1))
	seed(t, r, seedFood{provider: "cnf", id: "database", name: "Test pie, plain database food", dataset: dsCNF})
	ai := seedSaved(t, r, "photo:ai", "Test pie, ai", "ai_estimate", "", savedNut(1, 1, 1, 1))
	foods, err := r.SearchGramScalableFoods("test pie", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(foods) != 4 || foods[0].ID != owner.ID || foods[1].ID != second.ID || foods[2].ProviderID != "database" || foods[3].ID != ai.ID {
		t.Fatalf("got %+v, want owner rows in ID order, database, then AI-saved", foods)
	}
}

// A query that is a whole comma part (or its plural) ranks first in its tier, before length:
// "Rice, cooked, NFS" beats the shorter "Rice cake", which has no whole comma part.
func TestSearchPrefersWholeCommaPartOverLength(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "cake", name: "Rice cake", dataset: dsFoundation},
		seedFood{provider: "cnf", id: "cooked", name: "Rice, cooked, NFS", dataset: dsCNF},
	)
	want := []string{"Rice, cooked, NFS", "Rice cake"}
	for _, limit := range []int{5, 20} {
		if got := search(t, r, "rice", limit); !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: got %v, want %v", limit, got, want)
		}
	}
}

// The plural counts as the whole part too ("Rices, plain" for "rice"), and a USDA programme
// note on a row does not stop its comma part from counting.
func TestSearchWholeCommaPartIncludesPluralAndUSDANoteRows(t *testing.T) {
	r := testRepository(t)
	seed(t, r,
		seedFood{provider: "usda_fdc", id: "cake", name: "Rice cake", dataset: dsFoundation},
		seedFood{provider: "usda_fdc", id: "plural", name: "Rices, plain (includes foods for USDA's food distribution program)", dataset: dsFoundation},
		seedFood{provider: "cnf", id: "cooked", name: "Rice, cooked, NFS", dataset: dsCNF},
	)
	got := search(t, r, "rice", 20)
	if len(got) != 3 || got[2] != "Rice cake" {
		t.Fatalf("got %v, want the two comma-part rows before Rice cake", got)
	}
}
