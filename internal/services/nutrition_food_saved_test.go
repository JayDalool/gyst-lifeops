package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
)

// GYST-241 (c2, c5, c7): the edit of a saved food. Fictional names and numbers.

const zAll = "ai:kcal,protein_g,carbs_g,fat_g"

func savedFood(t *testing.T, s *Service, id, name, prov, mask string, n models.Nutrients) models.NutritionFood {
	t.Helper()
	f, err := s.Repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{Provider: "user", ProviderID: id, Name: name,
		NormalizedName: NormalizeFoodName(name), Basis: "per_100g", Nutrients: n, DataProvenance: prov, DatasetVersion: mask}, clock.FormatInstant(s.Now()))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// savedSvc is diaryService with its database kept, to count rows.
func savedSvc(t *testing.T) (*Service, *time.Time) {
	t.Helper()
	s, db := testServiceDB(t)
	cur := time.Date(2026, 11, 16, 15, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return cur }
	savedDBs[s] = db
	return s, &cur
}

var savedDBs = map[*Service]*sql.DB{}

// rowsOf counts every version of a food: a refused or empty edit must add none.
func rowsOf(t *testing.T, s *Service, providerID string) int {
	t.Helper()
	var c int
	row := savedDBs[s].QueryRow(`SELECT count(*) FROM nutrition_foods WHERE provider_id = ?`, providerID)
	if err := row.Scan(&c); err != nil {
		t.Fatal(err)
	}
	return c
}

func current(t *testing.T, s *Service, providerID string) models.NutritionFood {
	t.Helper()
	all, err := s.Repo.ListSavedFoods()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range all {
		if f.ProviderID == providerID {
			return f
		}
	}
	t.Fatalf("no current %s", providerID)
	return models.NutritionFood{}
}

func post(f models.NutritionFood) SavedFoodForm { return SavedFoodFormOf(f) }

func edited(t *testing.T, s *Service, f models.NutritionFood, in SavedFoodForm) (models.NutritionFood, error) {
	t.Helper()
	return s.EditSavedFood(context.Background(), DiaryActor{}, f.ID, in)
}

func wantInvalid(t *testing.T, err error, what string) {
	t.Helper()
	var inv *HealthValidationError
	if !errors.As(err, &inv) {
		t.Fatalf("%s: want a validation error, got %v", what, err)
	}
}

// c5, c7 (GYST-236 N2): posting the page back untouched writes nothing and
// keeps every number exactly, also when the text is another spelling of the
// same number. Red without the same-text and same-number rule: the value would
// be stored as the owner's and lose its AI label.
func TestEditSavedFoodUnchangedKeepsValueMaskAndProvenance(t *testing.T) {
	for _, spell := range []struct{ name, kcal string }{{"same text", ""}, {"0.040 for 0.04", "0.040"}} {
		s, _ := savedSvc(t)
		n := models.Nutrients{Kcal: cp(133.33333333333334), ProteinG: cp(0.04), FatG: cp(6)}
		f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", "ai:kcal,protein_g,fat_g", n)
		in := post(f)
		if spell.kcal != "" {
			in.Protein = spell.kcal
		}
		out, err := edited(t, s, f, in)
		if err != nil {
			t.Fatalf("%s: %v", spell.name, err)
		}
		if out.ID != f.ID || rowsOf(t, s, "photo:aa") != 1 {
			t.Fatalf("%s: an untouched post wrote a row", spell.name)
		}
		if *out.Kcal != 133.33333333333334 || *out.ProteinG != 0.04 || out.CarbsG != nil || out.DataProvenance != "ai_estimate" || out.DatasetVersion != "ai:kcal,protein_g,fat_g" {
			t.Fatalf("%s: %+v", spell.name, out)
		}
		if ev, _ := s.Repo.RecentAuditEvents(context.Background(), 10); len(ev) != 0 {
			t.Fatalf("%s: audit rows for no change: %+v", spell.name, ev)
		}
	}
}

// c5: one changed value is the owner's and leaves the mask; the others keep
// their labels. The last AI value changed or cleared makes the food the owner's.
func TestEditSavedFoodMaskFollowsWhatTheOwnerChanged(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10), CarbsG: cp(20), FatG: cp(6)})
	in := post(f)
	in.Protein = "12"
	out, err := edited(t, s, f, in)
	if err != nil {
		t.Fatal(err)
	}
	if out.DatasetVersion != "ai:kcal,carbs_g,fat_g" || out.DataProvenance != "ai_estimate" || *out.ProteinG != 12 || out.Version != 2 {
		t.Fatalf("one change: %+v", out)
	}
	// Clear one: NULL, never 0, and no longer an estimate.
	in = post(out)
	in.Kcal = " "
	out, err = edited(t, s, out, in)
	if err != nil || out.Kcal != nil || out.DatasetVersion != "ai:carbs_g,fat_g" {
		t.Fatalf("cleared: %v %+v", err, out)
	}
	// Type over the rest: the food is the owner's, with an empty mask.
	in = post(out)
	in.Carbs, in.Fat = "21", "7"
	out, err = edited(t, s, out, in)
	if err != nil || out.DataProvenance != "user" || out.DatasetVersion != "" || out.Estimated().Any() {
		t.Fatalf("all typed over: %v %+v", err, out)
	}
	// Clearing every value is refused, and nothing is written.
	before := rowsOf(t, s, "photo:aa")
	in = post(out)
	in.Kcal, in.Protein, in.Carbs, in.Fat, in.Fibre = "", "", "", "", ""
	_, err = edited(t, s, out, in)
	wantInvalid(t, err, "all cleared")
	if rowsOf(t, s, "photo:aa") != before {
		t.Fatal("a refused edit wrote a row")
	}
}

// A damaged mask is rewritten as the writer's own form once the food is edited,
// and a value left alone stays labelled.
func TestEditSavedFoodRenameKeepsEveryMaskBitAndProvenance(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", "ai:protein_g", models.Nutrients{Kcal: cp(200), ProteinG: cp(10)})
	in := post(f)
	in.Name = "Test goulash two"
	out, err := edited(t, s, f, in)
	if err != nil {
		t.Fatal(err)
	}
	if out.Name != "Test goulash two" || out.Version != 2 || out.DataProvenance != "ai_estimate" || out.DatasetVersion != "ai:protein_g" {
		t.Fatalf("%+v", out)
	}
	broken := savedFood(t, s, "photo:bb", "Test pie", "ai_estimate", "junk", models.Nutrients{Kcal: cp(100), FatG: cp(3)})
	in = post(broken)
	in.Name = "Test pie two"
	out, err = edited(t, s, broken, in)
	if err != nil || out.DatasetVersion != "ai:kcal,fat_g" {
		t.Fatalf("broken mask on rename: %v %+v", err, out)
	}
}

// c5, c6: typed values and bounds. Each value the owner types faces the limit;
// an AI value left alone does not.
func TestEditSavedFoodRefusesBadValues(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10), CarbsG: cp(20), FatG: cp(6)})
	for _, tc := range []struct{ name, field, val string }{
		{"thousands comma", "kcal", "1,000"}, {"NaN", "kcal", "NaN"}, {"Inf", "protein", "Inf"}, {"negative", "fat", "-1"},
		{"text", "carbs", "lots"}, {"901 kcal", "kcal", "901"}, {"101 g", "protein", "101"}, {"101 g fibre", "fibre", "101"},
		{"p+c+f 111 g", "protein", "75"}, // 75 + 20 + 6 = 101 is fine; 111 below
	} {
		in := post(f)
		switch tc.field {
		case "kcal":
			in.Kcal = tc.val
		case "protein":
			in.Protein = tc.val
		case "carbs":
			in.Carbs = tc.val
		case "fat":
			in.Fat = tc.val
		case "fibre":
			in.Fibre = tc.val
		}
		if tc.name == "p+c+f 111 g" {
			in.Protein, in.Carbs, in.Fat = "50", "55", "6"
		}
		_, err := edited(t, s, f, in)
		var inv *HealthValidationError
		if !errors.As(err, &inv) {
			t.Errorf("%s accepted: %v", tc.name, err)
		}
	}
	if rowsOf(t, s, "photo:aa") != 1 {
		t.Fatal("a refused edit wrote a row")
	}
	// 900 and 100 are the edges and are kept; 110 g of macros is the edge too.
	in := post(f)
	in.Kcal, in.Protein, in.Carbs, in.Fat = "900", "50", "50", "10"
	if _, err := edited(t, s, f, in); err != nil {
		t.Fatalf("edges refused: %v", err)
	}
}

// R2: m*100/g lands just above 110 for some portions; such an AI food must
// still be renamed, edited and made Inactive. Red without the float tolerance:
// every edit of that food would fail the p+c+f check.
func TestEditSavedFoodFloatNoiseOnTheMacroSum(t *testing.T) {
	g, total := 0.5, 0.55 // the photo rule's edge: grams + min(1, grams/10)
	per := total * 100 / g
	if per <= 110 {
		t.Fatalf("premise: %v is not above 110", per)
	}
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test crumb", "ai_estimate", zAll, models.Nutrients{Kcal: cp(400), ProteinG: cp(per / 2), CarbsG: cp(per / 2), FatG: cp(0)})
	in := post(f)
	in.Name = "Test crumb two"
	out, err := edited(t, s, f, in)
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	in = post(out)
	in.Fibre = "2"
	if out, err = edited(t, s, out, in); err != nil {
		t.Fatalf("edit: %v", err)
	}
	in = post(out)
	in.Active = "0"
	off, err := edited(t, s, out, in)
	if err != nil {
		t.Fatalf("Inactive: %v", err)
	}
	// The tolerance hides noise only: a real 0.1 g over is still refused.
	in = post(off)
	in.Fat = "0.1"
	_, err = edited(t, s, off, in)
	wantInvalid(t, err, "110.1 g of macros")
}

// An AI kcal above 900 per 100 g (the photo rule allows it in a small portion)
// is kept when untouched; a newly typed number above 900 is refused.
func TestEditSavedFoodUntouchedKcalAboveBoundIsKept(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test crumb", "ai_estimate", zAll, models.Nutrients{Kcal: cp(1000), ProteinG: cp(1), CarbsG: cp(1), FatG: cp(1)})
	in := post(f)
	in.Name = "Test crumb two"
	out, err := edited(t, s, f, in)
	if err != nil || *out.Kcal != 1000 || !out.Estimated().Kcal {
		t.Fatalf("untouched 1000 kcal: %v %+v", err, out)
	}
	in = post(out)
	in.Kcal = "1001"
	_, err = edited(t, s, out, in)
	wantInvalid(t, err, "typed 1001 kcal")
}

// R3 and N1: the URL id decides the food. A hidden id of another food, an old
// version, or a Status moved in another tab is a stale page: 409, nothing written.
func TestEditSavedFoodMovedPageIsRefused(t *testing.T) {
	s, _ := savedSvc(t)
	a := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10)})
	b := savedFood(t, s, "photo:bb", "Test pie", "ai_estimate", zAll, models.Nutrients{Kcal: cp(100), ProteinG: cp(5)})
	in := post(a)
	in.ID = strconv.FormatInt(b.ID, 10) // hidden id of the other food
	in.Kcal = "250"
	if _, err := edited(t, s, a, in); !errors.Is(err, ErrSavedFoodMoved) {
		t.Fatalf("hidden id of another food: %v", err)
	}
	in = post(a)
	in.Version, in.Kcal = "7", "250"
	if _, err := edited(t, s, a, in); !errors.Is(err, ErrSavedFoodMoved) {
		t.Fatalf("hidden version: %v", err)
	}
	in = post(a)
	in.WasActive, in.Kcal = "0", "250" // another tab made it Inactive
	if _, err := edited(t, s, a, in); !errors.Is(err, ErrSavedFoodMoved) {
		t.Fatalf("hidden Status: %v", err)
	}
	for _, id := range []string{"photo:aa", "photo:bb"} {
		if rowsOf(t, s, id) != 1 {
			t.Fatalf("%s written by a refused post", id)
		}
	}
	if cur := current(t, s, "photo:aa"); *cur.Kcal != 200 {
		t.Fatalf("value changed: %+v", cur)
	}
	// The page of an old version posts to its own (superseded) id: stale too.
	in = post(a)
	in.Kcal = "210"
	if _, err := edited(t, s, a, in); err != nil {
		t.Fatal(err)
	}
	in.Kcal = "220"
	if _, err := edited(t, s, a, in); !errors.Is(err, ErrSavedFoodMoved) {
		t.Fatalf("old version posted again: %v", err)
	}
	// Not a saved food at all.
	db := catalogueFood(t, s, "9", "Test banana", cp(89), nil, nil)
	if _, err := s.EditSavedFood(context.Background(), DiaryActor{}, db.ID, post(db)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("database food opened: %v", err)
	}
}

// R7: one post that changes the values and the Status writes both audit
// actions, with the row that is current afterwards as target and fixed words
// only (GYST-236 B12).
func TestEditSavedFoodAuditRows(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test secret goulash name", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10)})
	in := post(f)
	in.Kcal, in.Active = "333", "0"
	out, err := edited(t, s, f, in)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := s.Repo.RecentAuditEvents(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range ev {
		got[e.Action] = e.Detail + "|" + e.TargetRef
		if strings.Contains(e.Detail+e.TargetRef, "secret") || strings.Contains(e.Detail+e.TargetRef, "333") {
			t.Errorf("audit row carries a name or value: %+v", e)
		}
	}
	target := "food:" + strconv.FormatInt(out.ID, 10)
	if got["nutrition.food.update"] != "saved food changed|"+target || got["nutrition.food.archive"] != "saved food made inactive|"+target || len(ev) != 2 {
		t.Fatalf("audit rows %v (want both, target %s)", got, target)
	}
	in = post(out)
	in.Active = "1"
	if _, err := edited(t, s, out, in); err != nil {
		t.Fatal(err)
	}
	ev, _ = s.Repo.RecentAuditEvents(context.Background(), 10)
	if len(ev) != 3 || ev[0].Action != "nutrition.food.archive" || ev[0].Detail != "saved food made active" {
		t.Fatalf("made active: %+v", ev)
	}
}

// c5 (B8): names. The page's name rule is the camera's plus no format
// characters, and an active food of the same name refuses a rename.
func TestEditSavedFoodNames(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10)})
	catalogueFood(t, s, "9", "Test banana, raw", cp(89), nil, nil)
	for name, bad := range map[string]string{"empty": "   ", "control": "Test\x07goulash", "zero width": "Test​goulash", "bidi": "Test‮goulash", "long": strings.Repeat("a", 121), "taken": "test  BANANA, raw"} {
		in := post(f)
		in.Name = bad
		_, err := edited(t, s, f, in)
		var inv *HealthValidationError
		if !errors.As(err, &inv) {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := post(f)
	in.Name = "  Test   goulash  two "
	out, err := edited(t, s, f, in)
	if err != nil || out.Name != "Test goulash two" || out.NormalizedName != "test goulash two" {
		t.Fatalf("%v %+v", err, out)
	}
}

// c2: the amount edit of a linked saved-food row keeps its label and rounding;
// a row whose provenance differs from its food's is refused, values unchanged,
// with a message that is true for a linked row (R6). Red without the guard.
func TestUpdateDiaryAmountOfSavedFoodRow(t *testing.T) {
	s, _ := savedSvc(t)
	f := savedFood(t, s, "photo:aa", "Test goulash", "ai_estimate", "ai:kcal,protein_g", models.Nutrients{Kcal: cp(133.33333333333334), ProteinG: cp(0.04), CarbsG: cp(20)})
	ctx := context.Background()
	res, err := s.AddDiaryItem(ctx, DiaryActor{}, models.NewDiaryItem{IdempotencyKey: newKey(), MealSlot: "dinner", FoodID: f.ID, Unit: "g", Amount: 100})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateDiaryItemAmount(ctx, DiaryActor{}, res.ItemID, 137); err != nil {
		t.Fatal(err)
	}
	it, _ := s.Repo.GetDiaryItem(res.ItemID)
	if want := 133.33333333333334 * 137 / 100; *it.Kcal < want-0.006 || *it.Kcal > want+0.006 || *it.Kcal*100 != float64(int64(*it.Kcal*100+0.5)) {
		t.Fatalf("kcal %v, want %v at 0.01", *it.Kcal, want)
	}
	if e := it.Estimated(); !e.Kcal || !e.ProteinG || e.CarbsG {
		t.Fatalf("label after the amount edit %+v", e)
	}
	// A row typed by the owner but linked to the AI food.
	g, kc := 100.0, 222.0
	_, ids, _, err := s.Repo.CreateMealWithItems(ctx, repository.DiaryMealInsert{LocalDate: s.TodayString(), MealSlot: "dinner", CreatedVia: "camera", IdempotencyKey: newKey(), CreatedAt: clock.FormatInstant(s.Now())},
		[]repository.DiaryItemInsert{{FoodID: &f.ID, FoodVersion: &f.Version, Name: "Test goulash", Unit: "g", Amount: g, Grams: &g, QuantityProvenance: "user_confirmed", NutritionProv: "user", Nutrients: models.Nutrients{Kcal: &kc}}})
	if err != nil {
		t.Fatal(err)
	}
	err = s.UpdateDiaryItemAmount(ctx, DiaryActor{}, ids[0], 200)
	var inv *HealthValidationError
	if !errors.As(err, &inv) || strings.Contains(inv.Error(), "no food") || !strings.Contains(inv.Error(), "nutrition") {
		t.Fatalf("want the linked-row message, got %v", err)
	}
	if again, _ := s.Repo.GetDiaryItem(ids[0]); *again.Kcal != 222 {
		t.Fatalf("a refused edit changed the value: %v", *again.Kcal)
	}
}

// c4 (B9): 20 My foods that merely contain the query come first and used to
// cut off everything after them; a saved food named exactly as the query is
// kept. With no saved food the cut is the plain one (c8).
func TestSearchFoodsKeepsExactNameSavedFood(t *testing.T) {
	s, _ := savedSvc(t)
	for i := 0; i < 25; i++ {
		if err := s.Repo.CreateHealthFood(&models.HealthFood{Name: fmt.Sprintf("My zqx stew %02d", i), Active: true, Kcal: cp(100)}); err != nil {
			t.Fatal(err)
		}
	}
	plain, err := s.SearchFoods(context.Background(), "zqx stew")
	if err != nil || len(plain) != diarySearchLimit {
		t.Fatalf("plain cut: %d %v", len(plain), err)
	}
	for _, f := range plain {
		if f.SavedFood() {
			t.Fatal("no saved food exists")
		}
	}
	savedFood(t, s, "photo:aa", "Zqx stew", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10)})
	savedFood(t, s, "photo:bb", "Zqx stew sauce", "ai_estimate", zAll, models.Nutrients{Kcal: cp(200), ProteinG: cp(10)})
	got, err := s.SearchFoods(context.Background(), "zqx stew")
	if err != nil || len(got) != diarySearchLimit {
		t.Fatalf("%d %v", len(got), err)
	}
	found := false
	for _, f := range got {
		if f.SavedFood() && f.NormalizedName == "zqx stew" {
			found = true
		}
		if f.SavedFood() && f.NormalizedName == "zqx stew sauce" {
			t.Error("a partial-name saved food was kept")
		}
	}
	if !found {
		t.Fatal("the exact-name saved food fell off the cut")
	}
}
