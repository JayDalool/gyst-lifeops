package app

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/foodimport"
)

// GYST-194 c4. The fixture is a made-up FDC-shaped zip; its pin is computed here.

const fixtureJSON = `{"FoundationFoods":[
 {"fdcId":900001,"description":"Test fruit, raw","foodNutrients":[{"nutrient":{"id":1008},"amount":52.5},{"nutrient":{"id":1005},"amount":13.1}]},
 {"fdcId":900002,"description":"Test nothing","foodNutrients":[]},
 {"fdcId":900003,"description":"Test negative","foodNutrients":[{"nutrient":{"id":1005},"amount":-1}]}]}`

type foodsFixture struct {
	dir, dbPath, zipPath string
	src                  foodimport.Source
}

func newFoodsFixture(t *testing.T, migrate bool) foodsFixture {
	t.Helper()
	dir := t.TempDir()
	f := foodsFixture{dir: dir, dbPath: filepath.Join(dir, "lifeops.db"), zipPath: filepath.Join(dir, "foods.zip")}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("foods.json")
	w.Write([]byte(fixtureJSON))
	zw.Close()
	if err := os.WriteFile(f.zipPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	f.src = foodimport.Source{Key: "test_foundation", Kind: "foundation", Provider: "usda_fdc", DatasetVersion: "fdc-foundation-test", Family: "fdc-foundation-",
		Bytes: int64(buf.Len()), SHA256: hex.EncodeToString(sum[:])}
	d, err := db.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if migrate {
		if err := db.Migrate(d, filepath.Join("..", "..", "migrations")); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	return f
}

func (f foodsFixture) lookup(key string) (foodimport.Source, bool) {
	if key == f.src.Key {
		return f.src, true
	}
	return foodimport.Source{}, false
}

func (f foodsFixture) rows(t *testing.T) int {
	t.Helper()
	d, err := sql.Open("sqlite", "file:"+f.dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM nutrition_foods`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f foodsFixture) run(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	args := append([]string{"import", "-source", "test_foundation", "-file", f.zipPath, "-db", f.dbPath}, extra...)
	err := runFoods(&out, args, func(string) string { return "" }, time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC), f.lookup)
	return out.String(), err
}

func TestFoodsRequestedOnlyMatchesTheFirstArgument(t *testing.T) {
	for args, want := range map[string]bool{"lifeops foods import": true, "lifeops": false, "lifeops -db foods": false, "lifeops backup": false} {
		if got := foodsRequested(strings.Fields(args)); got != want {
			t.Errorf("%q: %v", args, got)
		}
	}
}

func TestFoodsImportIsADryRunByDefault(t *testing.T) {
	f := newFoodsFixture(t, true)
	out, err := f.run(t)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DRY RUN", "sha256:          ok", "read:            3", "inserted:        1", "superseded:      0", "unchanged:       0", "archived:        0", "skipped:         2", "no_nutrients", "out_of_range_carbs_g", "name_shortened:  0"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if f.rows(t) != 0 {
		t.Fatal("a dry run wrote")
	}
}

// The dry run opens the database read-only: SQLite itself refuses a write.
func TestDryRunConnectionCannotWrite(t *testing.T) {
	f := newFoodsFixture(t, true)
	d, err := db.OpenReadOnly(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO nutrition_foods (provider, provider_id, name, normalized_name, basis, data_provenance, created_at)
 VALUES ('cnf', 'x', 'x', 'x', 'per_100g', 'database', '2026-11-25T10:00:00.000000000Z')`); err == nil {
		t.Fatal("a read-only connection accepted a write")
	}
	if _, err := db.OpenReadOnly(filepath.Join(f.dir, "missing.db")); err == nil {
		// sql.Open is lazy: the missing file shows on first use.
		d2, _ := db.OpenReadOnly(filepath.Join(f.dir, "missing.db"))
		if err := d2.Ping(); err == nil {
			t.Fatal("a missing database was created or accepted")
		}
		d2.Close()
	}
}

func TestFoodsImportApplyWritesAndMatchesTheDryRun(t *testing.T) {
	f := newFoodsFixture(t, true)
	dry, err := f.run(t)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := f.run(t, "-apply")
	if err != nil {
		t.Fatal(err)
	}
	if f.rows(t) != 1 || !strings.Contains(applied, "mode:            APPLY") {
		t.Fatalf("%d rows\n%s", f.rows(t), applied)
	}
	// Same counts in both modes: only the mode line differs.
	strip := func(s string) string {
		var keep []string
		for _, l := range strings.Split(s, "\n") {
			if !strings.HasPrefix(l, "mode:") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	}
	if strip(dry) != strip(applied) {
		t.Fatalf("dry run:\n%s\napply:\n%s", dry, applied)
	}
	again, err := f.run(t, "-apply")
	if err != nil || !strings.Contains(again, "inserted:        0") || !strings.Contains(again, "unchanged:       1") || f.rows(t) != 1 {
		t.Fatalf("%v\n%s", err, again)
	}
}

func TestFoodsImportRefusalsWriteNothing(t *testing.T) {
	f := newFoodsFixture(t, true)
	// The real pins do not match the fixture file: exit non-zero, nothing written.
	var out bytes.Buffer
	err := RunFoods(&out, []string{"import", "-source", "usda_fdc_foundation", "-file", f.zipPath, "-db", f.dbPath, "-apply"}, func(string) string { return "" }, time.Now())
	if err == nil || !strings.Contains(err.Error(), "sha256") || !strings.Contains(out.String(), "MISMATCH") || f.rows(t) != 0 {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for name, args := range map[string][]string{
		"unknown source": {"import", "-source", "nope", "-file", f.zipPath, "-db", f.dbPath, "-apply"},
		"no file":        {"import", "-source", "test_foundation", "-db", f.dbPath},
		"no subcommand":  {"export"},
		"extra argument": {"import", "-source", "test_foundation", "-file", f.zipPath, "-db", f.dbPath, "oops"},
		"missing file":   {"import", "-source", "test_foundation", "-file", filepath.Join(f.dir, "none.zip"), "-db", f.dbPath, "-apply"},
	} {
		var o bytes.Buffer
		if err := runFoods(&o, args, func(string) string { return "" }, time.Now(), f.lookup); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if f.rows(t) != 0 {
		t.Fatal("a refused run wrote")
	}
}

// -apply never migrates: a database without the diary migration is refused and left as it was.
func TestFoodsApplyRefusesAnUnmigratedDatabase(t *testing.T) {
	f := newFoodsFixture(t, false)
	if _, err := f.run(t, "-apply"); err == nil || !strings.Contains(err.Error(), foodimport.RequiredMigration) {
		t.Fatalf("%v", err)
	}
	d, _ := sql.Open("sqlite", "file:"+f.dbPath+"?mode=ro")
	defer d.Close()
	var n int
	d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'nutrition_foods'`).Scan(&n)
	if n != 0 {
		t.Fatal("the importer created tables")
	}
}
