package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"lifeops-tracker/internal/models"
)

// GYST-241: saved foods (the owner's photo foods) in the catalogue. Fictional
// names and numbers only; nothing here calls a provider.

const savedAt = "2026-12-02T10:00:00.000000000Z"
const savedLater = "2026-12-02T11:00:00.000000000Z"

func savedNut(k, p, c, f float64) models.Nutrients {
	return models.Nutrients{Kcal: &k, ProteinG: &p, CarbsG: &c, FatG: &f}
}

func seedSaved(t *testing.T, r *Repository, id, name, prov, mask string, n models.Nutrients) models.NutritionFood {
	t.Helper()
	f, err := r.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{Provider: "user", ProviderID: id, Name: name,
		NormalizedName: strings.ToLower(name), Basis: "per_100g", Nutrients: n, DataProvenance: prov, DatasetVersion: mask}, savedAt)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// c4 (Q2, 19A F8): within one match group an owner-typed saved food ranks like
// My foods (first), a database food next, and an AI-saved food last. Red when
// sourceRankSQL has no AI-saved branch: the AI food would rank with My foods.
func TestSavedFoodRankInsideItsTier(t *testing.T) {
	r := testRepository(t)
	seed(t, r, seedFood{provider: "cnf", id: "1", name: "Zqx stew a", dataset: dsCNF})
	seedSaved(t, r, "photo:b", "Zqx stew b", "ai_estimate", "ai:kcal,protein_g,carbs_g,fat_g", savedNut(200, 10, 20, 6))
	seedSaved(t, r, "photo:c", "Zqx stew c", "user", "", savedNut(200, 10, 20, 6))
	got, err := r.SearchNutritionFoods("zqx stew", 20)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Zqx stew c", "Zqx stew a", "Zqx stew b"}; fmt.Sprint(names(got)) != fmt.Sprint(want) {
		t.Fatalf("order %v, want %v", names(got), want)
	}
	// The same rule on the photo's exact-name lookup.
	seed(t, r, seedFood{provider: "cnf", id: "2", name: "Zqx pie", dataset: dsCNF})
	seedSaved(t, r, "photo:d", "Zqx pie", "ai_estimate", "", savedNut(200, 10, 20, 6))
	byName, err := r.GramScalableFoodsByName([]string{"zqx pie"})
	if err != nil {
		t.Fatal(err)
	}
	if len(byName) != 2 || byName[0].Provider != "cnf" || !byName[1].SavedFood() {
		t.Fatalf("exact-name lookup order %v", names(byName))
	}
}

// c4: with 16,000 database foods, an AI-saved food whose whole name is the
// query is still found within 20, and for a partial query no AI-saved food
// sits above a database food of its tier.
func TestSavedFoodAmongSixteenThousand(t *testing.T) {
	r := testRepository(t)
	var foods []models.NutritionFood
	for i := 0; i < 16000; i++ {
		n := fmt.Sprintf("Zqx stew style %05d", i)
		foods = append(foods, models.NutritionFood{Provider: "cnf", ProviderID: fmt.Sprint(i), Name: n, NormalizedName: strings.ToLower(n),
			Basis: "per_100g", Nutrients: savedNut(1, 1, 1, 1), DataProvenance: "database", DatasetVersion: dsCNF})
	}
	if _, err := r.ApplyNutritionFoodBatch(context.Background(), foods, savedAt); err != nil {
		t.Fatal(err)
	}
	seedSaved(t, r, "photo:aa", "Zqx stew", "ai_estimate", "ai:kcal,protein_g,carbs_g,fat_g", savedNut(200, 10, 20, 6))
	seedSaved(t, r, "photo:bb", "Zqx stew style 7", "ai_estimate", "", savedNut(200, 10, 20, 6))
	exact, err := r.SearchGramScalableFoods("zqx stew", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(exact) == 0 || exact[0].Name != "Zqx stew" {
		t.Fatalf("exact name not first: %v", names(exact))
	}
	partial, err := r.SearchGramScalableFoods("zqx stew style", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range partial {
		if f.SavedFood() {
			t.Fatalf("AI-saved food %q above database foods of its tier: %v", f.Name, names(partial))
		}
	}
}

// c5: the edit page only ever opens the owner's photo foods.
func TestGetSavedFoodOnlyPhotoFoods(t *testing.T) {
	r := testRepository(t)
	seed(t, r, seedFood{provider: "usda_fdc", id: "9", name: "Test banana", dataset: dsFNDDS})
	seed(t, r, seedFood{provider: "cnf", id: "9", name: "Test cnf banana", dataset: dsCNF})
	mirror := seedSaved(t, r, "health_food:3", "Test mirror", "user", "", savedNut(1, 1, 1, 1))
	saved := seedSaved(t, r, "photo:aa", "Test goulash", "ai_estimate", "", savedNut(200, 10, 20, 6))
	var db []models.NutritionFood
	db, _ = r.SearchNutritionFoods("test banana", 5)
	for _, f := range append(db, mirror) {
		if _, err := r.GetSavedFood(f.ID); err == nil {
			t.Errorf("%s/%s opened as a saved food", f.Provider, f.ProviderID)
		}
	}
	if _, err := r.GetSavedFood(99999); err == nil {
		t.Error("unknown id opened")
	}
	if got, err := r.GetSavedFood(saved.ID); err != nil || got.Name != "Test goulash" {
		t.Fatalf("saved food not opened: %v", err)
	}
}

func edit(f models.NutritionFood) SavedFoodWrite {
	return SavedFoodWrite{ID: f.ID, Version: f.Version, WasArchived: f.ArchivedAt != "", Name: f.Name, NormalizedName: f.NormalizedName,
		Nutrients: f.Nutrients, Provenance: f.DataProvenance, Mask: f.DatasetVersion, Archived: f.ArchivedAt != ""}
}

// c5 (GYST-236 B8): editing an Inactive food keeps it Inactive. A new version
// has to carry archived_at; the insert alone would bring the food back into
// use. Red without carrying archived_at into the new version.
func TestUpdateSavedFoodKeepsInactive(t *testing.T) {
	r := testRepository(t)
	f := seedSaved(t, r, "photo:aa", "Test goulash", "ai_estimate", "", savedNut(200, 10, 20, 6))
	w := edit(f)
	w.Archived = true
	inactive, err := r.UpdateSavedFood(context.Background(), w, savedAt)
	if err != nil || inactive.ArchivedAt == "" || inactive.Version != f.Version {
		t.Fatalf("Status only: %v %+v (want the same version, archived)", err, inactive)
	}
	w = edit(inactive)
	w.Name, w.NormalizedName, w.NewVersion = "Test goulash two", "test goulash two", true
	renamed, err := r.UpdateSavedFood(context.Background(), w, savedLater)
	if err != nil {
		t.Fatal(err)
	}
	if renamed.Version != 2 || renamed.ArchivedAt != savedAt || renamed.SupersededAt != "" {
		t.Fatalf("new version of an Inactive food: version %d archived %q (want 2 and the old archived_at)", renamed.Version, renamed.ArchivedAt)
	}
	if left, _ := r.SearchNutritionFoods("test goulash", 20); len(left) != 0 {
		t.Fatalf("Inactive food found by search after an edit: %v", names(left))
	}
	// Active again: the new version is current and findable.
	w = edit(renamed)
	w.Archived = false
	back, err := r.UpdateSavedFood(context.Background(), w, savedLater)
	if err != nil || back.ArchivedAt != "" {
		t.Fatalf("made active: %v %+v", err, back)
	}
	if found, _ := r.SearchNutritionFoods("test goulash two", 20); len(found) != 1 {
		t.Fatal("made-active food not found")
	}
}

// Nothing changed writes nothing: no new version and no new timestamp.
func TestUpdateSavedFoodNoChangeWritesNothing(t *testing.T) {
	r := testRepository(t)
	f := seedSaved(t, r, "photo:aa", "Test goulash", "ai_estimate", "", savedNut(200, 10, 20, 6))
	out, err := r.UpdateSavedFood(context.Background(), edit(f), savedLater)
	if err != nil || out.ID != f.ID || out.Version != 1 {
		t.Fatalf("%v %+v", err, out)
	}
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM nutrition_foods WHERE provider_id = 'photo:aa'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows %d %v", n, err)
	}
}

// c5 (N1): a page drawn from an old version, or before a Status change in
// another tab, is refused and nothing is written.
func TestUpdateSavedFoodMovedIsRefused(t *testing.T) {
	r := testRepository(t)
	f := seedSaved(t, r, "photo:aa", "Test goulash", "ai_estimate", "", savedNut(200, 10, 20, 6))
	w := edit(f)
	w.Name, w.NormalizedName, w.NewVersion = "Test goulash two", "test goulash two", true
	if _, err := r.UpdateSavedFood(context.Background(), w, savedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := r.UpdateSavedFood(context.Background(), w, savedLater); !errors.Is(err, ErrSavedFoodMoved) {
		t.Fatalf("old version: %v", err)
	}
	cur, _ := r.ListSavedFoods()
	w = edit(cur[0])
	w.WasArchived = true // the tab thought it was Inactive
	if _, err := r.UpdateSavedFood(context.Background(), w, savedLater); !errors.Is(err, ErrSavedFoodMoved) {
		t.Fatalf("Status moved: %v", err)
	}
	var n int
	_ = r.db.QueryRow(`SELECT count(*) FROM nutrition_foods WHERE provider_id = 'photo:aa'`).Scan(&n)
	if n != 2 {
		t.Fatalf("a refused edit wrote a row: %d", n)
	}
}

// c5 (B8): a rename or an Inactive-to-Active change onto a name that another
// active food holds is refused, and nothing is written. Red without the check.
func TestUpdateSavedFoodNameHolders(t *testing.T) {
	r := testRepository(t)
	ctx := context.Background()
	seed(t, r, seedFood{provider: "cnf", id: "1", name: "Test cnf rice", dataset: dsCNF})
	seedSaved(t, r, "photo:other", "Test other saved", "user", "", savedNut(1, 1, 1, 1))
	seedSaved(t, r, "health_food:7", "Test mirror name", "user", "", savedNut(1, 1, 1, 1))
	mine := models.HealthFood{Name: "Test  Protein   Shake", Serving: "1 scoop", Active: true, Kcal: func() *float64 { v := 100.0; return &v }()}
	if err := r.CreateHealthFood(&mine); err != nil {
		t.Fatal(err)
	}
	f := seedSaved(t, r, "photo:aa", "Test goulash", "ai_estimate", "", savedNut(200, 10, 20, 6))
	for _, name := range []string{"Test cnf rice", "test other saved", "test protein shake"} {
		w := edit(f)
		w.Name, w.NormalizedName, w.NewVersion, w.CheckName = name, strings.ToLower(name), true, true
		if _, err := r.UpdateSavedFood(ctx, w, savedAt); !errors.Is(err, ErrSavedFoodNameTaken) {
			t.Errorf("%q: %v", name, err)
		}
	}
	// The mirror of a My food is not asked: its My food is, and it is not named so.
	w := edit(f)
	w.Name, w.NormalizedName, w.NewVersion, w.CheckName = "Test mirror name", "test mirror name", true, true
	if _, err := r.UpdateSavedFood(ctx, w, savedAt); err != nil {
		t.Errorf("mirror name refused: %v", err)
	}
	var n int
	_ = r.db.QueryRow(`SELECT count(*) FROM nutrition_foods WHERE provider_id = 'photo:aa'`).Scan(&n)
	if n != 2 {
		t.Fatalf("rows %d: refused edits must write nothing (one new version for the mirror name)", n)
	}
	// Inactive to Active onto a name that is taken meanwhile.
	g := seedSaved(t, r, "photo:gg", "Test pie", "user", "", savedNut(1, 1, 1, 1))
	w = edit(g)
	w.Archived = true
	g2, _ := r.UpdateSavedFood(ctx, w, savedAt)
	seed(t, r, seedFood{provider: "cnf", id: "2", name: "Test pie", dataset: dsCNF})
	w = edit(g2)
	w.Archived, w.CheckName = false, true
	if _, err := r.UpdateSavedFood(ctx, w, savedLater); !errors.Is(err, ErrSavedFoodNameTaken) {
		t.Fatalf("reactivation onto a taken name: %v", err)
	}
}

// Rows are never deleted and an old version keeps its values.
func TestSavedFoodVersionsAreImmutable(t *testing.T) {
	r := testRepository(t)
	f := seedSaved(t, r, "photo:aa", "Test goulash", "ai_estimate", "", savedNut(200, 10, 20, 6))
	w := edit(f)
	k := 250.0
	w.Nutrients.Kcal, w.NewVersion, w.Provenance, w.Mask = &k, true, "ai_estimate", "ai:protein_g,carbs_g,fat_g"
	if _, err := r.UpdateSavedFood(context.Background(), w, savedAt); err != nil {
		t.Fatal(err)
	}
	old, _ := r.GetSavedFood(f.ID)
	if *old.Kcal != 200 || old.SupersededAt == "" || old.DatasetVersion != "" {
		t.Fatalf("old version changed: %+v", old)
	}
	if _, err := r.db.Exec(`DELETE FROM nutrition_foods WHERE id = ?`, f.ID); err == nil {
		t.Fatal("a delete was allowed")
	}
}
