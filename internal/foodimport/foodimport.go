// Package foodimport loads the free public food databases (USDA FoodData
// Central Foundation, SR Legacy and FNDDS, and the Canadian Nutrient File) into
// nutrition_foods (GYST-194). It reads the pinned zip files in place, maps each
// food to per-100 g values exactly as published, and writes through the
// catalogue's versioning so logged diary items never change.
//
// Sources, licences and the pinned hashes are in docs/DATA_SOURCES.md; a test
// keeps that file and the pins below equal.
package foodimport

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// RequiredMigration holds the table and triggers the importer relies on. The
// importer never migrates.
const RequiredMigration = "20261116120000_nutrition_diary.sql"

// RequiredGroupsMigration holds nutrition_food_groups, where each food's
// published group is written (GYST-243).
const RequiredGroupsMigration = "20261212100000_nutrition_food_groups.sql"

// batchSize rows per write transaction keeps each one short under the server's
// 5 s busy_timeout.
const batchSize = 500

// Source is one pinned file.
type Source struct {
	Key            string // the --source value
	Kind           string // "foundation", "sr_legacy", "survey" or "cnf"
	Provider       string // nutrition_foods.provider
	DatasetVersion string // stored per row (40 characters at most)
	Family         string // dataset_version prefix shared by every release of the source
	URL            string
	Bytes          int64
	SHA256         string
}

// Sources are the four pinned files, checked 2026-11-24.
var Sources = []Source{
	{Key: "usda_fdc_foundation", Kind: "foundation", Provider: "usda_fdc", DatasetVersion: "fdc-foundation-2026-10-29", Family: "fdc-foundation-",
		URL:   "https://fdc.nal.usda.gov/fdc-datasets/FoodData_Central_foundation_food_json_2026-10-29.zip",
		Bytes: 696866, SHA256: "dd414cc9f1a132626bad354ef6655972c78b44aff14f16114dc899708663c579"},
	{Key: "usda_fdc_sr_legacy", Kind: "sr_legacy", Provider: "usda_fdc", DatasetVersion: "fdc-sr-legacy-2018-04", Family: "fdc-sr-legacy-",
		URL:   "https://fdc.nal.usda.gov/fdc-datasets/FoodData_Central_sr_legacy_food_json_2018-04.zip",
		Bytes: 13456312, SHA256: "0fe8ae486a2c8eb42cb96413f058deb51863a46c8fb8eeb4b1fb45006dd338ef"},
	{Key: "usda_fdc_fndds", Kind: "survey", Provider: "usda_fdc", DatasetVersion: "fdc-fndds-2024-10-31", Family: "fdc-fndds-",
		URL:   "https://fdc.nal.usda.gov/fdc-datasets/FoodData_Central_survey_food_json_2024-10-31.zip",
		Bytes: 3835292, SHA256: "dfb06ae7ddc397ccd570b91c14b75438ab2ba39f64f22d321f61d4a52a77f3eb"},
	{Key: "cnf", Kind: "cnf", Provider: "cnf", DatasetVersion: "cnf-2026", Family: "cnf-",
		URL:   "https://open.canada.ca/data/dataset/1b6139bd-ed7e-4043-bc28-ff00e10f3109/resource/019f2a90-e3a9-489d-b6e1-f74f4ba1d006/download/cnf_fcen_all-files-data_2026.zip",
		Bytes: 26656195, SHA256: "f5faad8977ee6bbdd9d69c8649077cacd87d8658ad200509a4047db1e29edcdd"},
}

// Lookup finds a pinned source by its --source value.
func Lookup(key string) (Source, bool) {
	for _, s := range Sources {
		if s.Key == key {
			return s, true
		}
	}
	return Source{}, false
}

// Keys lists the --source values.
func Keys() []string {
	keys := make([]string, len(Sources))
	for i, s := range Sources {
		keys[i] = s.Key
	}
	return keys
}

var (
	// ErrHashMismatch: the file is not the pinned release. Nothing is read.
	ErrHashMismatch = errors.New("file does not match the pinned sha256")
	// ErrWrongShape: the zip does not hold the files or fields this source has.
	ErrWrongShape = errors.New("file is not the expected dataset")
	// ErrMigrationMissing: the database lacks the diary migration.
	ErrMigrationMissing = errors.New("database has not applied " + RequiredMigration + " and " + RequiredGroupsMigration)
	// ErrArchiveBrake: the file would archive too much of the family. Nothing is
	// written, in a dry run or an apply.
	ErrArchiveBrake = errors.New("refusing: the file holds too little of the dataset already stored")
)

// Options is one run. Source is a field, not a lookup, so tests can pin a tiny
// fixture of their own.
type Options struct {
	Source Source
	File   string
	Apply  bool
	// At is the run's single instant (clock.FormatInstant), written to every
	// superseded_at, created_at and archived_at.
	At string
	// SkipHash lets tests read an unpinned fixture; the CLI never sets it.
	SkipHash bool
}

// Result is what a run did, or in a dry run would do.
type Result struct {
	Source        Source
	HashOK        bool
	Applied       bool
	Read          int
	Inserted      int
	Versioned     int
	Unchanged     int
	Archived      int
	Skipped       map[string]int
	NameShortened int
}

// SkippedTotal is the number of foods read but not imported.
func (r Result) SkippedTotal() int {
	n := 0
	for _, c := range r.Skipped {
		n += c
	}
	return n
}

// SkipReasons lists the reasons in a stable order.
func (r Result) SkipReasons() []string {
	reasons := make([]string, 0, len(r.Skipped))
	for k := range r.Skipped {
		reasons = append(reasons, k)
	}
	sort.Strings(reasons)
	return reasons
}

// parsed is a whole file mapped: the importable foods, every provider id the
// file named (skipped ones too, so a food that turned unusable is not archived
// as if it had been dropped), and the counts.
type parsed struct {
	foods     []models.NutritionFood
	seen      map[string]bool
	imported  map[string]bool
	read      int
	skipped   map[string]int
	shortened int
}

func newParsed() *parsed {
	return &parsed{seen: map[string]bool{}, imported: map[string]bool{}, skipped: map[string]int{}}
}

// Run imports one source. A dry run (Apply false) reads, maps and counts but
// writes nothing; its counts are the ones an apply would report.
func Run(ctx context.Context, repo *repository.Repository, opt Options) (Result, error) {
	res := Result{Source: opt.Source, Applied: opt.Apply, Skipped: map[string]int{}}
	data, err := readVerified(opt.File, opt.Source, opt.SkipHash)
	if err != nil {
		return res, err
	}
	res.HashOK = true
	for _, m := range []string{RequiredMigration, RequiredGroupsMigration} {
		ok, err := repo.MigrationApplied(ctx, m)
		if err != nil {
			return res, err
		}
		if !ok {
			return res, ErrMigrationMissing
		}
	}

	p, err := parseData(data, opt.Source)
	if err != nil {
		return res, err
	}
	res.Read, res.Skipped, res.NameShortened = p.read, p.skipped, p.shortened

	// The brake comes before any write, so a truncated or wrong file archives
	// nothing and a partly written import cannot be what trips it.
	if p.read == 0 {
		return res, fmt.Errorf("%w: the file held no foods", ErrArchiveBrake)
	}
	family, err := repo.CurrentFamilyFoods(ctx, opt.Source.Provider, opt.Source.Family)
	if err != nil {
		return res, err
	}
	var absent []int64
	matched := 0
	for _, f := range family {
		if p.seen[f.ProviderID] {
			matched++
		} else {
			absent = append(absent, f.ID)
		}
	}
	if len(family) > 0 && matched*2 < len(family) {
		return res, fmt.Errorf("%w: the file has %d of the %d foods stored for %s", ErrArchiveBrake, matched, len(family), opt.Source.Family)
	}
	res.Archived = len(absent)

	if !opt.Apply {
		c, err := repo.PlanNutritionFoodImport(ctx, p.foods)
		res.Inserted, res.Versioned, res.Unchanged = c.Inserted, c.Versioned, c.Unchanged
		return res, err
	}
	for start := 0; start < len(p.foods); start += batchSize {
		end := min(start+batchSize, len(p.foods))
		c, err := repo.ApplyNutritionFoodBatch(ctx, p.foods[start:end], opt.At)
		res.Inserted += c.Inserted
		res.Versioned += c.Versioned
		res.Unchanged += c.Unchanged
		if err != nil {
			return res, err
		}
	}
	n, err := repo.ArchiveNutritionFoods(ctx, absent, opt.At)
	res.Archived = n
	return res, err
}

// afterVerify is a test hook that runs between hashing and parsing, to prove
// the bytes parsed are the bytes hashed.
var afterVerify func()

// readVerified reads the file once and checks the pin on those bytes. Parsing
// the same bytes means the file cannot be swapped between the hash check and
// the read; the original path is never opened again (GYST-194 review).
func readVerified(path string, src Source, skipHash bool) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !skipHash {
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != src.SHA256 || int64(len(data)) != src.Bytes {
			return nil, fmt.Errorf("%w (%s: want %s, %d bytes; got %s, %d bytes)", ErrHashMismatch, src.Key, src.SHA256, src.Bytes, got, len(data))
		}
	}
	if afterVerify != nil {
		afterVerify()
	}
	return data, nil
}

func parseData(data []byte, src Source) (*parsed, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWrongShape, err)
	}
	switch src.Kind {
	case "foundation", "sr_legacy", "survey":
		return parseFDC(zr, src)
	case "cnf":
		return parseCNF(zr, src)
	}
	return nil, fmt.Errorf("%w: unknown kind %q", ErrWrongShape, src.Kind)
}

// food builds the catalogue row common to every source. Values are stored as
// published: the Canadian licence forbids changing them.
func food(src Source, providerID, description string, fastFood bool, n models.Nutrients, p *parsed) (models.NutritionFood, string) {
	name, shortened := finalName(description, fastFood)
	if name == "" || strings.TrimSpace(description) == "" {
		return models.NutritionFood{}, "no_name"
	}
	normalized := services.NormalizeFoodName(name)
	if normalized == "" || len([]rune(normalized)) > maxNameRunes || len(providerID) > 120 || providerID == "" {
		return models.NutritionFood{}, "malformed"
	}
	if reason := checkRange(n); reason != "" {
		return models.NutritionFood{}, reason
	}
	if !n.Any() {
		return models.NutritionFood{}, "no_nutrients"
	}
	if shortened {
		p.shortened++
	}
	return models.NutritionFood{
		Provider: src.Provider, ProviderID: providerID, Name: name, NormalizedName: normalized,
		Basis: "per_100g", Nutrients: n, DataProvenance: "database", DatasetVersion: src.DatasetVersion,
	}, ""
}

// groupOf builds the stored group text: a prefix naming the dataset's own
// scheme, then the group exactly as published. Nothing is stored for an empty
// or over-long group (the table allows 120 characters); the food is then "other".
func groupOf(prefix, group string) string {
	group = strings.TrimSpace(group)
	if group == "" || len([]rune(prefix+group)) > 120 {
		return ""
	}
	return prefix + group
}

// checkRange mirrors the nutrition_foods CHECKs so a row the database would
// refuse is counted by reason instead of aborting a batch.
func checkRange(n models.Nutrients) string {
	for _, c := range []struct {
		field string
		v     *float64
		max   float64
	}{{"kcal", n.Kcal, 10000}, {"protein_g", n.ProteinG, 1000}, {"carbs_g", n.CarbsG, 1000}, {"fat_g", n.FatG, 1000}, {"fiber_g", n.FiberG, 1000}} {
		if c.v != nil && !(*c.v >= 0 && *c.v <= c.max) { // also false for NaN
			return "out_of_range_" + c.field
		}
	}
	return ""
}

// add records one food outcome. A duplicate id in one file would hit the
// catalogue's unique index mid-batch, so the second is skipped.
func (p *parsed) add(f models.NutritionFood, providerID, reason string) {
	p.read++
	if providerID != "" {
		p.seen[providerID] = true
		if reason == "" && p.imported[providerID] {
			reason = "duplicate_id"
		}
	}
	if reason != "" {
		p.skipped[reason]++
		return
	}
	p.imported[providerID] = true
	p.foods = append(p.foods, f)
}
