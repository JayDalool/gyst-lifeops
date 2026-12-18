package foodimport

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// Every food and number below is fictional and built here from Go literals.
// FDC-shaped JSON follows the public-domain FoodData Central layout. The
// Canadian Nutrient File licence is not public domain, so no real CNF row or
// value is copied: the CNF fixture has made-up names, codes and amounts
// (GYST-194).

const at1 = "2026-11-25T10:00:00.000000000Z"
const at2 = "2026-11-26T10:00:00.000000000Z"

func f64(v float64) *float64 { return &v }

type nut struct {
	id  int
	amt float64
}

func fdcFoodJSON(id int64, desc, category string, nuts ...nut) map[string]any {
	fn := []map[string]any{}
	for _, n := range nuts {
		fn = append(fn, map[string]any{"type": "FoodNutrient", "nutrient": map[string]any{"id": n.id, "name": "x", "unitName": "g"}, "amount": n.amt})
	}
	f := map[string]any{"fdcId": id, "description": desc, "foodNutrients": fn}
	if category != "" {
		f["foodCategory"] = map[string]any{"description": category}
	}
	return f
}

func writeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.zip")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(out)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// fdcZip wraps foods the way FoodData Central does: one JSON object with one
// member named for the dataset. A nil entry is a JSON null.
func fdcZip(t *testing.T, topKey string, foods ...any) string {
	t.Helper()
	if foods == nil {
		foods = []any{} // an empty list, not JSON null
	}
	body, err := json.Marshal(map[string]any{topKey: foods})
	if err != nil {
		t.Fatal(err)
	}
	return writeZip(t, map[string]string{"dataset.json": string(body)})
}

func testSource(kind, version, family string) Source {
	p := map[string]string{"cnf": "cnf"}[kind]
	if p == "" {
		p = "usda_fdc"
	}
	return Source{Key: "test_" + kind, Kind: kind, Provider: p, DatasetVersion: version, Family: family}
}

func testRepo(t *testing.T, migrate bool) (*repository.Repository, *sql.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "lifeops.db"))
	if err != nil {
		t.Fatal(err)
	}
	if migrate {
		if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { database.Close() })
	return repository.New(database), database
}

func run(t *testing.T, repo *repository.Repository, src Source, file string, apply bool, at string) (Result, error) {
	t.Helper()
	return Run(context.Background(), repo, Options{Source: src, File: file, Apply: apply, At: at, SkipHash: true})
}

func mustRun(t *testing.T, repo *repository.Repository, src Source, file string, apply bool, at string) Result {
	t.Helper()
	res, err := run(t, repo, src, file, apply, at)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

func rowCount(t *testing.T, d *sql.DB, where string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM nutrition_foods WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var (
	foundationSrc = testSource("foundation", "fdc-foundation-2026-10-29", "fdc-foundation-")
	srSrc         = testSource("sr_legacy", "fdc-sr-legacy-2018-04", "fdc-sr-legacy-")
	surveySrc     = testSource("survey", "fdc-fndds-2024-10-31", "fdc-fndds-")
	cnfSrc        = testSource("cnf", "cnf-2026", "cnf-")
)

// c1: each FDC kind and the CNF zip import with the right provider and id.
func TestImportEachSourceKind(t *testing.T) {
	repo, d := testRepo(t, true)
	for _, c := range []struct {
		src  Source
		file string
		id   string
	}{
		{foundationSrc, fdcZip(t, "FoundationFoods", fdcFoodJSON(900001, "Test fruit, raw", "Fruits", nut{1008, 52})), "900001"},
		{srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(900002, "Test grain, cooked", "Cereal", nut{1003, 3})), "900002"},
		{surveySrc, fdcZip(t, "SurveyFoods", fdcFoodJSON(900003, "Test soup", "", nut{1004, 2.5})), "900003"},
		{cnfSrc, cnfZip(t, []cnfRow{{"7001", "Test Maple Toast", "20", "5"}}, []cnfAmt{{"7001", "208", "250.5"}}), "7001"},
	} {
		res := mustRun(t, repo, c.src, c.file, true, at1)
		if res.Read != 1 || res.Inserted != 1 {
			t.Fatalf("%s: %+v", c.src.Kind, res)
		}
		if rowCount(t, d, `provider = ? AND provider_id = ? AND basis = 'per_100g' AND data_provenance = 'database' AND dataset_version = ? AND brand = '' AND serving_label = '' AND serving_grams IS NULL`,
			c.src.Provider, c.id, c.src.DatasetVersion) != 1 {
			t.Fatalf("%s: row not stored as expected", c.src.Kind)
		}
	}
}

// c2: nutrient ids, fallbacks, NULL and exact values.
func TestFDCMappingFallbacksAndNull(t *testing.T) {
	repo, d := testRepo(t, true)
	file := fdcZip(t, "FoundationFoods",
		// kcal 1008 present: wins over 2048. Protein has nothing: NULL.
		fdcFoodJSON(1, "Test A", "", nut{1008, 100.25}, nut{2048, 99}, nut{1005, 10}, nut{1004, 1}, nut{1079, 2}),
		// kcal from 2048 when 1008 is missing; fat from 1085; fibre from 2033.
		fdcFoodJSON(2, "Test B", "", nut{2048, 80}, nut{2047, 70}, nut{1085, 3.5}, nut{2033, 4}),
		// kcal from 2047 last; carbohydrate has no fallback: 1050 is a different measure.
		fdcFoodJSON(3, "Test C", "", nut{2047, 60}, nut{1050, 12}),
		// An observed zero stays 0, a missing nutrient stays NULL.
		fdcFoodJSON(4, "Test D", "", nut{1008, 0}, nut{1003, 0}),
		// Values are stored exactly as published.
		fdcFoodJSON(5, "Test E", "", nut{1003, 0.1234567891}, nut{1008, 123.456789012345}),
	)
	res := mustRun(t, repo, foundationSrc, file, true, at1)
	if res.Inserted != 5 || res.SkippedTotal() != 0 {
		t.Fatalf("%+v", res)
	}
	get := func(id string) models.NutritionFood {
		var f models.NutritionFood
		err := d.QueryRow(`SELECT kcal, protein_g, carbs_g, fat_g, fiber_g FROM nutrition_foods WHERE provider_id = ?`, id).
			Scan(&f.Kcal, &f.ProteinG, &f.CarbsG, &f.FatG, &f.FiberG)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	eq := func(label string, got *float64, want *float64) {
		t.Helper()
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("%s = %v, want %v", label, deref(got), deref(want))
		}
	}
	a := get("1")
	eq("A kcal", a.Kcal, f64(100.25))
	eq("A protein", a.ProteinG, nil)
	eq("A carbs", a.CarbsG, f64(10))
	eq("A fat", a.FatG, f64(1))
	eq("A fibre", a.FiberG, f64(2))
	b := get("2")
	eq("B kcal", b.Kcal, f64(80))
	eq("B fat", b.FatG, f64(3.5))
	eq("B fibre", b.FiberG, f64(4))
	eq("B carbs", b.CarbsG, nil)
	c := get("3")
	eq("C kcal", c.Kcal, f64(60))
	eq("C carbs", c.CarbsG, nil)
	dd := get("4")
	eq("D kcal", dd.Kcal, f64(0))
	eq("D protein", dd.ProteinG, f64(0))
	eq("D carbs", dd.CarbsG, nil)
	e := get("5")
	eq("E protein", e.ProteinG, f64(0.1234567891))
	eq("E kcal", e.Kcal, f64(123.456789012345))
	// Missing means NULL in the table itself, not 0 (docs/RULES.md 3.2).
	if rowCount(t, d, `provider_id = '1' AND protein_g IS NULL`) != 1 || rowCount(t, d, `provider_id = '3' AND carbs_g IS NULL AND protein_g IS NULL AND fat_g IS NULL AND fiber_g IS NULL`) != 1 {
		t.Fatal("a missing nutrient was not stored as NULL")
	}
}

func deref(p *float64) any {
	if p == nil {
		return "NULL"
	}
	return *p
}

// c2: rows that break a CHECK, have nothing to store or are malformed are
// skipped and counted under their own reason, and read adds up.
func TestFDCSkipReasons(t *testing.T) {
	repo, d := testRepo(t, true)
	big := strings.Repeat("a", 121)
	file := fdcZip(t, "FoundationFoods",
		fdcFoodJSON(1, "Test OK", "", nut{1008, 50}),
		fdcFoodJSON(2, "Test negative carbs", "", nut{1008, 50}, nut{1005, -0.06}),
		fdcFoodJSON(3, "Test too many kcal", "", nut{1008, 10001}),
		fdcFoodJSON(4, "Test too much protein", "", nut{1003, 1001}),
		fdcFoodJSON(5, "Test nothing", "", nut{1162, 3}), // vitamin C only
		nil, // a JSON null entry, as in the 2026-04-30 release
		fdcFoodJSON(7, "   ", "", nut{1008, 50}),
		fdcFoodJSON(8, "Test twice", "", nut{1008, 50}, nut{1008, 51}),
		fdcFoodJSON(9, "Test twice but the same", "", nut{1008, 50}, nut{1008, 50}),
		fdcFoodJSON(1, "Test OK again", "", nut{1008, 60}),
		map[string]any{"description": "Test no id", "foodNutrients": []any{}},
		map[string]any{"fdcId": "not a number", "description": "Test bad id"},
		fdcFoodJSON(13, big, "", nut{1008, 50}), // long names are shortened, not skipped
	)
	res := mustRun(t, repo, foundationSrc, file, true, at1)
	want := map[string]int{
		"out_of_range_carbs_g": 1, "out_of_range_kcal": 1, "out_of_range_protein_g": 1, "no_nutrients": 1,
		"malformed": 3, "no_name": 1, "ambiguous_nutrient": 1, "duplicate_id": 1,
	}
	for k, n := range want {
		if res.Skipped[k] != n {
			t.Errorf("skipped[%s] = %d, want %d (all: %v)", k, res.Skipped[k], n, res.Skipped)
		}
	}
	if res.Read != 13 || res.Inserted != 3 || res.Read != res.Inserted+res.Unchanged+res.Versioned+res.SkippedTotal() {
		t.Fatalf("counts do not add up: %+v", res)
	}
	if res.NameShortened != 1 || rowCount(t, d, `length(name) <= 120 AND name LIKE '%…'`) != 1 {
		t.Fatalf("long name: %+v", res)
	}
}

// c3: the same release twice changes nothing.
func TestSecondRunChangesNothing(t *testing.T) {
	repo, d := testRepo(t, true)
	file := fdcZip(t, "SRLegacyFoods", fdcFoodJSON(1, "Test A", "", nut{1008, 1}), fdcFoodJSON(2, "Test B", "", nut{1008, 2}))
	mustRun(t, repo, srSrc, file, true, at1)
	res := mustRun(t, repo, srSrc, file, true, at2)
	if res.Inserted != 0 || res.Versioned != 0 || res.Archived != 0 || res.Unchanged != 2 {
		t.Fatalf("%+v", res)
	}
	if rowCount(t, d, `1 = 1`) != 2 {
		t.Fatal("row count changed")
	}
}

// c3 and the technical review: release B changes one food, drops one and adds
// one; the diary item that points at version 1 is untouched and deletes stay
// blocked; adding the archived or superseded row is refused.
func TestNewReleaseVersionsArchivesAndKeepsDiaryItems(t *testing.T) {
	repo, d := testRepo(t, true)
	v1 := srSrc
	v2 := srSrc
	v2.DatasetVersion = "fdc-sr-legacy-2019-01"
	other := fdcZip(t, "FoundationFoods", fdcFoodJSON(50, "Other family", "", nut{1008, 5}))
	mustRun(t, repo, foundationSrc, other, true, at1)
	repo.UpsertNutritionFoodVersion(context.Background(), models.NutritionFood{Provider: "user", ProviderID: "health_food:1", Name: "Mine", NormalizedName: "mine", Basis: "per_serving", DataProvenance: "user",
		Nutrients: models.Nutrients{Kcal: f64(1)}, DatasetVersion: "fdc-sr-legacy-mine"}, at1)

	mustRun(t, repo, v1, fdcZip(t, "SRLegacyFoods",
		fdcFoodJSON(1, "Test changes", "", nut{1008, 100}), fdcFoodJSON(2, "Test dropped", "", nut{1008, 200}), fdcFoodJSON(3, "Test same", "", nut{1008, 300})), true, at1)

	svc := services.New(repo)
	svc.Now = func() time.Time { return time.Date(2026, 11, 25, 15, 0, 0, 0, time.UTC) }
	var changedV1, droppedV1 int64
	d.QueryRow(`SELECT id FROM nutrition_foods WHERE provider_id = '1'`).Scan(&changedV1)
	d.QueryRow(`SELECT id FROM nutrition_foods WHERE provider_id = '2'`).Scan(&droppedV1)
	for i, id := range []int64{changedV1, droppedV1} {
		if _, err := svc.AddDiaryItem(context.Background(), services.DiaryActor{}, models.NewDiaryItem{
			IdempotencyKey: fmt.Sprintf("%032x", i+1), MealSlot: "lunch", FoodID: id, Unit: "g", Amount: 150}); err != nil {
			t.Fatal(err)
		}
	}
	type itemSnap struct {
		Name        string
		Kcal        float64
		FoodID, Ver int64
	}
	snap := func() []itemSnap {
		rows, err := d.Query(`SELECT i.name, i.kcal, i.food_id, i.food_version, f.name, f.kcal FROM nutrition_meal_items i JOIN nutrition_foods f ON f.id = i.food_id AND f.version = i.food_version ORDER BY i.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []itemSnap
		for rows.Next() {
			var s itemSnap
			var fname string
			var fkcal float64
			if err := rows.Scan(&s.Name, &s.Kcal, &s.FoodID, &s.Ver, &fname, &fkcal); err != nil {
				t.Fatal(err)
			}
			if s.Name != fname || fkcal != 100 && fkcal != 200 {
				t.Fatalf("item no longer joins its version: %+v %s %v", s, fname, fkcal)
			}
			out = append(out, s)
		}
		return out
	}
	before := snap()

	// Dry run first: same counts as the apply, and nothing written.
	fileB := fdcZip(t, "SRLegacyFoods",
		fdcFoodJSON(1, "Test changes", "", nut{1008, 110}), fdcFoodJSON(3, "Test same", "", nut{1008, 300}), fdcFoodJSON(4, "Test added", "", nut{1008, 400}))
	// File B is the whole release, three foods of the three stored: no brake.
	dry := mustRun(t, repo, v2, fileB, false, at2)
	if rowCount(t, d, `1 = 1`) != 5 {
		t.Fatal("dry run wrote")
	}
	got := mustRun(t, repo, v2, fileB, true, at2)
	if dry.Inserted != got.Inserted || dry.Versioned != got.Versioned || dry.Unchanged != got.Unchanged || dry.Archived != got.Archived {
		t.Fatalf("dry run %+v differs from apply %+v", dry, got)
	}
	// "Test same" keeps its content but a new release carries a new dataset_version, so it versions too.
	if got.Inserted != 1 || got.Versioned != 2 || got.Archived != 1 {
		t.Fatalf("%+v", got)
	}
	var ver int
	var superseded sql.NullString
	d.QueryRow(`SELECT version FROM nutrition_foods WHERE provider_id = '1' AND superseded_at IS NULL`).Scan(&ver)
	if ver != 2 {
		t.Fatalf("changed food is at version %d", ver)
	}
	d.QueryRow(`SELECT superseded_at FROM nutrition_foods WHERE provider_id = '1' AND version = 1`).Scan(&superseded)
	if !superseded.Valid || superseded.String != at2 {
		t.Fatalf("v1 superseded_at = %v", superseded)
	}
	if rowCount(t, d, `provider_id = '2' AND archived_at = ? AND superseded_at IS NULL`, at2) != 1 {
		t.Fatal("the dropped food was not archived")
	}
	if rowCount(t, d, `provider_id = '4' AND version = 1`) != 1 {
		t.Fatal("the added food is not version 1")
	}
	// Other families and My foods are never touched.
	if rowCount(t, d, `archived_at IS NOT NULL`) != 1 {
		t.Fatal("something else was archived")
	}
	// Logged items still join the exact rows they used.
	after := snap()
	if len(after) != 2 || after[0] != before[0] || after[1] != before[1] {
		t.Fatalf("diary items changed: %+v vs %+v", before, after)
	}
	// A delete is still blocked by the trigger.
	if _, err := d.Exec(`DELETE FROM nutrition_foods WHERE id = ?`, changedV1); err == nil {
		t.Fatal("delete was allowed")
	}
	// Logging the superseded or archived row is refused.
	for i, id := range []int64{changedV1, droppedV1} {
		_, err := svc.AddDiaryItem(context.Background(), services.DiaryActor{}, models.NewDiaryItem{
			IdempotencyKey: fmt.Sprintf("%032x", 100+i), MealSlot: "lunch", FoodID: id, Unit: "g", Amount: 10})
		if err == nil || !strings.Contains(err.Error(), "that food changed") {
			t.Fatalf("add of old row %d: %v", id, err)
		}
	}
	// A dropped food that comes back is searchable again (a new version).
	back := mustRun(t, repo, v2, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(1, "Test changes", "", nut{1008, 110}), fdcFoodJSON(2, "Test dropped", "", nut{1008, 200}),
		fdcFoodJSON(3, "Test same", "", nut{1008, 300}), fdcFoodJSON(4, "Test added", "", nut{1008, 400})), true, "2026-11-27T10:00:00.000000000Z")
	if back.Inserted != 0 || back.Versioned != 1 || rowCount(t, d, `provider_id = '2' AND superseded_at IS NULL AND archived_at IS NULL AND version = 2`) != 1 {
		t.Fatalf("%+v", back)
	}
}

// Technical review condition 1: a file that is empty or holds under half of
// the family never archives it, in a dry run or an apply.
func TestArchiveBrake(t *testing.T) {
	repo, d := testRepo(t, true)
	var foods []any
	for i := 1; i <= 4; i++ {
		foods = append(foods, fdcFoodJSON(int64(i), fmt.Sprintf("Test food %d", i), "", nut{1008, float64(i)}))
	}
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", foods...), true, at1)

	for _, apply := range []bool{false, true} {
		_, err := run(t, repo, srSrc, fdcZip(t, "SRLegacyFoods"), apply, at2) // zero foods
		if !errors.Is(err, ErrArchiveBrake) {
			t.Fatalf("empty file, apply=%v: %v", apply, err)
		}
		_, err = run(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", foods[0]), apply, at2) // 1 of 4
		if !errors.Is(err, ErrArchiveBrake) {
			t.Fatalf("1 of 4, apply=%v: %v", apply, err)
		}
		// A file of unrelated foods matches none of the stored ones.
		_, err = run(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(77, "Test elsewhere", "", nut{1008, 1})), apply, at2)
		if !errors.Is(err, ErrArchiveBrake) {
			t.Fatalf("unrelated file, apply=%v: %v", apply, err)
		}
	}
	if rowCount(t, d, `archived_at IS NOT NULL`) != 0 || rowCount(t, d, `1 = 1`) != 4 {
		t.Fatal("a refused run wrote")
	}
	// Exactly half is allowed.
	res := mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", foods[:2]...), true, at2)
	if res.Archived != 2 {
		t.Fatalf("%+v", res)
	}
	// A food that turned unusable in a new file is kept, not archived as dropped.
	res = mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", foods[0], fdcFoodJSON(2, "Test food 2", "", nut{1005, -1})), true, "2026-11-27T10:00:00.000000000Z")
	if res.Archived != 0 || res.Skipped["out_of_range_carbs_g"] != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestHashMismatchReadsAndWritesNothing(t *testing.T) {
	repo, d := testRepo(t, true)
	file := fdcZip(t, "FoundationFoods", fdcFoodJSON(1, "Test A", "", nut{1008, 1}))
	src := foundationSrc
	src.SHA256, src.Bytes = strings.Repeat("0", 64), 1
	_, err := Run(context.Background(), repo, Options{Source: src, File: file, Apply: true, At: at1})
	if !errors.Is(err, ErrHashMismatch) || rowCount(t, d, `1 = 1`) != 0 {
		t.Fatalf("%v", err)
	}
	// The right pin passes.
	raw, _ := os.ReadFile(file)
	sum := sha256.Sum256(raw)
	src.SHA256, src.Bytes = hex.EncodeToString(sum[:]), int64(len(raw))
	if _, err := Run(context.Background(), repo, Options{Source: src, File: file, Apply: true, At: at1}); err != nil {
		t.Fatal(err)
	}
}

func TestWrongShapeIsRefused(t *testing.T) {
	repo, d := testRepo(t, true)
	for name, file := range map[string]string{
		"wrong member":  fdcZip(t, "SurveyFoods", fdcFoodJSON(1, "Test", "", nut{1008, 1})),
		"not json":      writeZip(t, map[string]string{"x.json": "not json"}),
		"no json file":  writeZip(t, map[string]string{"x.txt": "hi"}),
		"not a zip":     filepath.Join(t.TempDir(), "missing.zip"),
		"cnf no header": writeZip(t, map[string]string{"Food_Name.csv": "a,b\n1,2\n", "Nutrient_Amount.csv": "Food_Code,Nutrient_Code,Nutrient_Amount\n"}),
	} {
		src := foundationSrc
		if strings.HasPrefix(name, "cnf") {
			src = cnfSrc
		}
		if _, err := run(t, repo, src, file, true, at1); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if rowCount(t, d, `1 = 1`) != 0 {
		t.Fatal("wrote")
	}
}

// The importer never migrates: a database without the diary migration is refused.
func TestApplyRefusesWithoutMigration(t *testing.T) {
	repo, d := testRepo(t, false)
	_, err := run(t, repo, foundationSrc, fdcZip(t, "FoundationFoods", fdcFoodJSON(1, "Test", "", nut{1008, 1})), true, at1)
	if !errors.Is(err, ErrMigrationMissing) {
		t.Fatalf("%v", err)
	}
	var n int
	if d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'nutrition_foods'`).Scan(&n); n != 0 {
		t.Fatal("the importer created the table")
	}
}

// Q2 and condition 2: the fast-food suffix survives the 120-rune cut, and two
// long names that cut equal stay two rows.
func TestNamesShorteningAndFastFoodSuffix(t *testing.T) {
	long := "Test beef, " + strings.Repeat("word ", 30) + ", tail"
	for _, fast := range []bool{false, true} {
		name, shortened := finalName(long, fast)
		if !shortened || len([]rune(name)) > 120 {
			t.Fatalf("fast=%v: %d runes %q", fast, len([]rune(name)), name)
		}
		if fast != strings.HasSuffix(name, " (older numbers)") {
			t.Fatalf("fast=%v: suffix wrong in %q", fast, name)
		}
	}
	// The cut is at a ", " when there is one early enough, else at the limit.
	n, _ := finalName("Alpha, "+strings.Repeat("b", 200), false)
	if n != "Alpha…" {
		t.Fatalf("%q", n)
	}
	n, _ = finalName(strings.Repeat("b", 200), true)
	if len([]rune(n)) != 120 || !strings.HasSuffix(n, "… (older numbers)") {
		t.Fatalf("%q", n)
	}
	// A short name only gains the suffix; the same input always gives the same output.
	n, shortened := finalName("  McTest Burger  ", true)
	if n != "McTest Burger (older numbers)" || shortened {
		t.Fatalf("%q", n)
	}
	if again, _ := finalName(long, true); again != func() string { x, _ := finalName(long, true); return x }() {
		t.Fatal("not deterministic")
	}
	// A name of exactly the limit is untouched (not fast food).
	exact := strings.Repeat("c", 120)
	if n, s := finalName(exact, false); n != exact || s {
		t.Fatal("a 120 rune name was cut")
	}
	// A name that fits only without the suffix is cut to leave room for it.
	if n, s := finalName(strings.Repeat("d", 110), true); !s || len([]rune(n)) != 120 {
		t.Fatalf("%d %v", len([]rune(n)), s)
	}

	repo, d := testRepo(t, true)
	a := "Test Fast Place, " + strings.Repeat("x", 140) + " one"
	b := "Test Fast Place, " + strings.Repeat("x", 140) + " two"
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(1, a, "Fast Foods", nut{1008, 1}), fdcFoodJSON(2, b, "Restaurant Foods", nut{1008, 2}),
		fdcFoodJSON(3, "Test home dish", "Baked Products", nut{1008, 3})), true, at1)
	if rowCount(t, d, `name LIKE '%(older numbers)'`) != 2 || rowCount(t, d, `name = 'Test home dish'`) != 1 {
		t.Fatal("suffix applied to the wrong rows")
	}
	// FNDDS "fast food" names are survey foods, not dated brand data: no suffix.
	mustRun(t, repo, surveySrc, fdcZip(t, "SurveyFoods", fdcFoodJSON(9, "Fast food, test sandwich", "", nut{1008, 5})), true, at1)
	if rowCount(t, d, `provider_id = '9' AND name = 'Fast food, test sandwich'`) != 1 {
		t.Fatal("FNDDS fast food was marked")
	}
}

// A shortened name is stored with the cut, and the normalized name fits the CHECK.
func TestEveryStoredNameFitsTheColumn(t *testing.T) {
	repo, d := testRepo(t, true)
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(1, strings.Repeat("İ", 119)+" (older)", "", nut{1008, 1})), true, at1)
	// Lowercasing may add runes; such a row is skipped, never an insert error.
	if rowCount(t, d, `length(normalized_name) > 120`) != 0 {
		t.Fatal("normalized name over the limit")
	}
}

func TestInstantStampIsTheRunsOwn(t *testing.T) {
	repo, d := testRepo(t, true)
	at := clock.FormatInstant(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC))
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(1, "Test", "", nut{1008, 1})), true, at)
	if rowCount(t, d, `created_at = ?`, at) != 1 {
		t.Fatal("created_at is not the run instant")
	}
}

// Review finding: the bytes that are parsed are the bytes that were hashed. A
// file swapped after the check must not be what is imported.
func TestParsedBytesAreTheHashedBytes(t *testing.T) {
	repo, d := testRepo(t, true)
	good := fdcZip(t, "FoundationFoods", fdcFoodJSON(1, "Test hashed", "", nut{1008, 1}))
	other := fdcZip(t, "FoundationFoods", fdcFoodJSON(2, "Test swapped", "", nut{1008, 2}))
	raw, _ := os.ReadFile(good)
	sum := sha256.Sum256(raw)
	src := foundationSrc
	src.SHA256, src.Bytes = hex.EncodeToString(sum[:]), int64(len(raw))
	afterVerify = func() {
		b, _ := os.ReadFile(other)
		os.WriteFile(good, b, 0o600)
	}
	defer func() { afterVerify = nil }()
	if _, err := Run(context.Background(), repo, Options{Source: src, File: good, Apply: true, At: at1}); err != nil {
		t.Fatal(err)
	}
	if rowCount(t, d, `provider_id = '1'`) != 1 || rowCount(t, d, `provider_id = '2'`) != 0 {
		t.Fatal("the file read after the hash check was imported")
	}
}

// Review finding: a food whose record cannot be decoded, but whose id can be
// read, counts as seen, so the stored copy is not archived as dropped.
func TestUndecodableFoodWithAnIdIsNotArchived(t *testing.T) {
	repo, d := testRepo(t, true)
	var foods []any
	for i := 1; i <= 4; i++ {
		foods = append(foods, fdcFoodJSON(int64(i), fmt.Sprintf("Test food %d", i), "", nut{1008, float64(i)}))
	}
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", foods...), true, at1)
	// Food 1 has a wrong-typed field before its id; food 2 after it.
	zipFile := writeZip(t, map[string]string{"x.json": `{"SRLegacyFoods":[
 {"description":{"bad":1},"fdcId":1,"foodNutrients":[]},
 {"fdcId":2,"description":"Test food 2","foodNutrients":"bad"},
 {"fdcId":3,"description":"Test food 3","foodNutrients":[{"nutrient":{"id":1008},"amount":3}]},
 {"fdcId":4,"description":"Test food 4","foodNutrients":[{"nutrient":{"id":1008},"amount":4}]}]}`})
	res := mustRun(t, repo, srSrc, zipFile, true, at2)
	if res.Archived != 0 || res.Skipped["malformed"] != 2 || rowCount(t, d, `archived_at IS NOT NULL`) != 0 {
		t.Fatalf("%+v", res)
	}
}

func groupRows(t *testing.T, d *sql.DB) map[string]string {
	t.Helper()
	rows, err := d.Query(`SELECT provider || '/' || provider_id, food_group FROM nutrition_food_groups`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, g string
		if err := rows.Scan(&k, &g); err != nil {
			t.Fatal(err)
		}
		out[k] = g
	}
	return out
}

// GYST-243: each food's published group is stored beside the row. FNDDS groups
// by the wweiaFoodCategory description, never by its numeric code, which is a
// different number for every food.
func TestImportStoresFoodGroups(t *testing.T) {
	repo, d := testRepo(t, true)
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods",
		fdcFoodJSON(11, "Test candy", "Sweets", nut{1008, 400}),
		fdcFoodJSON(12, "Test plain", "", nut{1008, 1}), // no group: no row
	), true, at1)
	survey := fdcFoodJSON(21, "Test yogurt", "", nut{1008, 60})
	survey["wweiaFoodCategory"] = map[string]any{"wweiaFoodCategoryCode": 8801, "wweiaFoodCategoryDescription": "Yogurt, Greek"}
	mustRun(t, repo, surveySrc, fdcZip(t, "SurveyFoods", survey), true, at1)
	mustRun(t, repo, cnfSrc, cnfZip(t, []cnfRow{{"7001", "Test Maple Toast", "20", "5"}}, []cnfAmt{{"7001", "208", "250.5"}}), true, at1)
	got := groupRows(t, d)
	want := map[string]string{"usda_fdc/11": "fdc:Sweets", "usda_fdc/21": "fndds:Yogurt, Greek", "cnf/7001": "cnf:5"}
	if len(got) != len(want) {
		t.Fatalf("groups %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

// GYST-243: a food imported before this ticket has no group row and its
// nutrition_foods row is unchanged, so a re-run must still fill the group, and
// must not mint a version.
func TestRerunFillsGroupsWithoutNewVersions(t *testing.T) {
	repo, d := testRepo(t, true)
	file := fdcZip(t, "SRLegacyFoods", fdcFoodJSON(11, "Test candy", "Sweets", nut{1008, 400}))
	mustRun(t, repo, srSrc, file, true, at1)
	if _, err := d.Exec(`DELETE FROM nutrition_food_groups`); err != nil {
		t.Fatal(err)
	}
	res := mustRun(t, repo, srSrc, file, true, at2)
	if res.Unchanged != 1 || res.Inserted != 0 || res.Versioned != 0 {
		t.Fatalf("%+v", res)
	}
	if rowCount(t, d, `1 = 1`) != 1 {
		t.Fatal("a re-run added a version")
	}
	if got := groupRows(t, d); got["usda_fdc/11"] != "fdc:Sweets" {
		t.Fatalf("group not refilled: %v", got)
	}
	// A changed published group is updated in place.
	moved := fdcZip(t, "SRLegacyFoods", fdcFoodJSON(11, "Test candy", "Beverages", nut{1008, 400}))
	mustRun(t, repo, srSrc, moved, true, at2)
	if got := groupRows(t, d); got["usda_fdc/11"] != "fdc:Beverages" || rowCount(t, d, `1 = 1`) != 1 {
		t.Fatalf("group not updated: %v", got)
	}
}

func TestDryRunWritesNoGroup(t *testing.T) {
	repo, d := testRepo(t, true)
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(11, "Test candy", "Sweets", nut{1008, 400})), false, at1)
	if got := groupRows(t, d); len(got) != 0 {
		t.Fatalf("a dry run wrote groups: %v", got)
	}
}

func TestOverlongGroupIsNotStored(t *testing.T) {
	repo, d := testRepo(t, true)
	mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(11, "Test candy", strings.Repeat("x", 130), nut{1008, 400})), true, at1)
	if got := groupRows(t, d); len(got) != 0 {
		t.Fatalf("stored %v", got)
	}
	if rowCount(t, d, `1 = 1`) != 1 {
		t.Fatal("the food itself was not imported")
	}
}

func TestApplyRefusesWithoutGroupsMigration(t *testing.T) {
	repo, d := testRepo(t, true)
	if _, err := d.Exec(`DELETE FROM schema_migrations WHERE filename = ?`, RequiredGroupsMigration); err != nil {
		t.Fatal(err)
	}
	_, err := run(t, repo, foundationSrc, fdcZip(t, "FoundationFoods", fdcFoodJSON(1, "Test", "", nut{1008, 1})), true, at1)
	if !errors.Is(err, ErrMigrationMissing) {
		t.Fatalf("%v", err)
	}
}

// GYST-243 review: a food that was grouped and whose file now has no usable
// group (missing, or too long to keep) must lose its stored group, so it falls
// back to "other" instead of keeping a stale icon. No version is made, and a
// dry run leaves the stored group alone.
func TestRerunClearsGroupWhenFileHasNone(t *testing.T) {
	for name, category := range map[string]string{"missing": "", "overlong": strings.Repeat("x", 130)} {
		t.Run(name, func(t *testing.T) {
			repo, d := testRepo(t, true)
			mustRun(t, repo, srSrc, fdcZip(t, "SRLegacyFoods", fdcFoodJSON(11, "Test candy", "Sweets", nut{1008, 400})), true, at1)
			var oldID int64
			if err := d.QueryRow(`SELECT id FROM nutrition_foods WHERE provider_id = '11'`).Scan(&oldID); err != nil {
				t.Fatal(err)
			}
			again := fdcZip(t, "SRLegacyFoods", fdcFoodJSON(11, "Test candy", category, nut{1008, 400}))
			mustRun(t, repo, srSrc, again, false, at2) // dry run
			if got := groupRows(t, d); got["usda_fdc/11"] != "fdc:Sweets" {
				t.Fatalf("a dry run changed the group: %v", got)
			}
			res := mustRun(t, repo, srSrc, again, true, at2)
			if res.Unchanged != 1 || res.Versioned != 0 || rowCount(t, d, `1 = 1`) != 1 {
				t.Fatalf("%+v", res)
			}
			if got := groupRows(t, d); len(got) != 0 {
				t.Fatalf("stale group kept: %v", got)
			}
			// What the resolver reads for an old diary id: no group, so "other".
			keys, err := repo.FoodKeysByID(t.Context(), []int64{oldID})
			if err != nil || len(keys) != 1 {
				t.Fatalf("keys %v %v", keys, err)
			}
			groups, err := repo.FoodGroups(t.Context(), []repository.FoodKey{keys[oldID]})
			if err != nil || services.FoodCategory(groups[keys[oldID]]) != services.CategoryOther {
				t.Fatalf("groups %v err %v", groups, err)
			}
		})
	}
}
