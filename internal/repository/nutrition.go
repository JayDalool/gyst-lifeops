package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"lifeops-tracker/internal/models"
)

// Food diary storage (Issue #207). Timestamps are written by the service
// (clock.FormatInstant); nothing here reads the SQL clock.

// ErrDiaryItemState means an item was not in the state the change needs
// (already archived, not archived, or not found).
var ErrDiaryItemState = errors.New("diary item is not in the expected state")

// NutritionDayTotals sums the live items (live item in a live meal) per local
// day from..to inclusive. A day with no live item is absent. Each sum is nil
// when no item has the nutrient; Gaps counts the items that lack it. Estimated
// is the AI-estimate subset (GYST-180): the one place provenance is counted.
func (r *Repository) NutritionDayTotals(from, to string) (map[string]models.NutritionDayTotals, error) {
	// One read transaction: both reads see the same snapshot, so Estimated is
	// always a subset of the total shown beside it, even while a meal is saved
	// (GYST-180). SQLite in WAL mode fixes the snapshot at the first read.
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT m.local_date, COUNT(*),
 SUM(i.kcal), COUNT(*) - COUNT(i.kcal),
 SUM(i.protein_g), COUNT(*) - COUNT(i.protein_g),
 SUM(i.carbs_g), COUNT(*) - COUNT(i.carbs_g),
 SUM(i.fat_g), COUNT(*) - COUNT(i.fat_g),
 SUM(i.fiber_g), COUNT(*) - COUNT(i.fiber_g)
 FROM nutrition_meal_items i JOIN nutrition_meals m ON m.id = i.meal_id
 WHERE i.archived_at IS NULL AND m.archived_at IS NULL AND m.local_date >= ? AND m.local_date <= ?
 GROUP BY m.local_date`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]models.NutritionDayTotals{}
	for rows.Next() {
		var t models.NutritionDayTotals
		if err := rows.Scan(&t.Date, &t.Items,
			&t.Sum.Kcal, &t.Gaps.Kcal, &t.Sum.ProteinG, &t.Gaps.ProteinG, &t.Sum.CarbsG, &t.Gaps.CarbsG,
			&t.Sum.FatG, &t.Gaps.FatG, &t.Sum.FiberG, &t.Gaps.FiberG); err != nil {
			return nil, err
		}
		out[t.Date] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if afterDayTotalsRead != nil {
		afterDayTotalsRead() // test seam: a write here must not reach the second read
	}
	if err := addEstimated(tx, out, from, to); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// afterDayTotalsRead is nil outside tests.
var afterDayTotalsRead func()

// addEstimated fills Estimated per day (GYST-180). Which values still count as
// AI estimates is decided by models.ItemEstimated, the same rule the diary rows
// use. An item counts when ANY of its four values is still an estimate; the
// kcal and protein subtotals take only the values that are.
func addEstimated(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, out map[string]models.NutritionDayTotals, from, to string) error {
	rows, err := q.Query(`SELECT m.local_date, i.nutrition_provenance, i.grams, i.ai_est_grams,
 i.kcal, i.protein_g, i.carbs_g, i.fat_g, i.ai_est_kcal, i.ai_est_protein_g, i.ai_est_carbs_g, i.ai_est_fat_g, i.ai_kept_kcal, i.ai_kept_protein_g, i.ai_kept_carbs_g, i.ai_kept_fat_g, f.data_provenance, f.dataset_version
 FROM nutrition_meal_items i JOIN nutrition_meals m ON m.id = i.meal_id LEFT JOIN nutrition_foods f ON f.id = i.food_id AND f.version = i.food_version
 WHERE i.archived_at IS NULL AND m.archived_at IS NULL AND m.local_date >= ? AND m.local_date <= ?
 AND (f.data_provenance = 'ai_estimate' OR (i.food_id IS NULL AND i.nutrition_provenance IN ('ai_estimate', 'user') AND i.grams > 0 AND i.ai_est_grams > 0))`, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var date, prov string
		var grams, base *float64
		var saved, est models.Nutrients
		var kept models.AIKept
		var fprov, fmask sql.NullString
		if err := rows.Scan(&date, &prov, &grams, &base, &saved.Kcal, &saved.ProteinG, &saved.CarbsG, &saved.FatG,
			&est.Kcal, &est.ProteinG, &est.CarbsG, &est.FatG, &kept.Kcal, &kept.ProteinG, &kept.CarbsG, &kept.FatG, &fprov, &fmask); err != nil {
			return err
		}
		e := models.ItemEstimated(prov, grams, base, saved, est, foodLink(fprov, fmask), kept)
		if !e.Any() {
			continue
		}
		t := out[date]
		t.Estimated.Items++
		if e.Kcal {
			t.Estimated.Kcal = addTo(t.Estimated.Kcal, *saved.Kcal)
		}
		if e.ProteinG {
			t.Estimated.ProteinG = addTo(t.Estimated.ProteinG, *saved.ProteinG)
		}
		if e.CarbsG {
			t.Estimated.CarbsG = true
		}
		if e.FatG {
			t.Estimated.FatG = true
		}
		if e.ProteinG || e.CarbsG || e.FatG {
			t.Estimated.Macros = true
		}
		out[date] = t
	}
	return rows.Err()
}

func addTo(sum *float64, v float64) *float64 {
	if sum != nil {
		v += *sum
	}
	return &v
}

func foodLink(prov, mask sql.NullString) *models.FoodLink {
	if !prov.Valid {
		return nil
	}
	return &models.FoodLink{Provenance: prov.String, Mask: mask.String}
}

const nutritionFoodColumns = `id, provider, provider_id, version, name, brand, normalized_name, basis, serving_label, serving_grams,
 kcal, protein_g, carbs_g, fat_g, fiber_g, data_provenance, dataset_version, created_at, superseded_at, archived_at`

func scanNutritionFood(row scanner) (models.NutritionFood, error) {
	var f models.NutritionFood
	var superseded, archived sql.NullString
	err := row.Scan(&f.ID, &f.Provider, &f.ProviderID, &f.Version, &f.Name, &f.Brand, &f.NormalizedName, &f.Basis, &f.ServingLabel, &f.ServingGrams,
		&f.Kcal, &f.ProteinG, &f.CarbsG, &f.FatG, &f.FiberG, &f.DataProvenance, &f.DatasetVersion, &f.CreatedAt, &superseded, &archived)
	f.SupersededAt, f.ArchivedAt = superseded.String, archived.String
	return f, err
}

// GetNutritionFood returns one catalogue row (any version) by id.
func (r *Repository) GetNutritionFood(id int64) (models.NutritionFood, error) {
	return scanNutritionFood(r.db.QueryRow(`SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE id = ?`, id))
}

// escapeLike escapes the LIKE wildcards and the escape character itself.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// compactNameSQL removes the characters people leave out when they type a
// brand: "kitkat" must find "KIT KAT" (GYST-194). Spaces, hyphens and both
// apostrophes only; commas stay so "chicken breast" cannot match "chicken,
// breast" by accident.
const compactNameSQL = `replace(replace(replace(replace(normalized_name, ' ', ''), '-', ''), '''', ''), '’', '')`

// sourceRankSQL prefers My foods and recipes, then USDA Foundation, Canadian
// Nutrient File, USDA FNDDS and USDA SR Legacy. Foundation rows are analysed
// data; SR Legacy is the oldest.
const sourceRankSQL = `CASE
 WHEN provider = 'user' AND provider_id LIKE 'photo:%' AND data_provenance = 'ai_estimate' THEN 9
 WHEN provider IN ('user', 'recipe') THEN 0
 WHEN provider = 'usda_fdc' AND dataset_version LIKE 'fdc-foundation-%' THEN 1
 WHEN provider = 'cnf' THEN 2
 WHEN provider = 'usda_fdc' AND dataset_version LIKE 'fdc-fndds-%' THEN 3
 WHEN provider = 'usda_fdc' THEN 4
 ELSE 5 END`

// gramScalableSQL limits a search, before the LIMIT, to foods a gram row can be
// scaled from: per 100 g, or per serving with a gram weight, with at least one
// nutrient, and not the mirror of a My food. Filtering after the LIMIT let
// ineligible matches hide eligible ones (GYST-179).
const gramScalableSQL = `
 AND NOT (provider = 'user' AND provider_id LIKE 'health\_food:%' ESCAPE '\')
 AND (basis = 'per_100g' OR (basis = 'per_serving' AND serving_grams IS NOT NULL AND serving_grams > 0))
 AND (kcal IS NOT NULL OR protein_g IS NOT NULL OR carbs_g IS NOT NULL OR fat_g IS NOT NULL OR fiber_g IS NOT NULL)`

// nutritionSearchSQL is the one search both entry points share (GYST-194).
//
//	?1 escaped LIKE text of the query
//	?2 the same with spaces, hyphens and apostrophes removed
//	?3 the query itself   ?4 LIMIT
//
// Rank tiers: the exact name; the query as a whole first word ("egg, whole",
// "eggs", never "eggnog"); any other prefix; a later word starting with it;
// anything else that contains it; and last, names that match only once spaces
// are ignored ("kitkat"). Within each tier, owner and recipe foods come first
// and AI-saved foods last (GYST-241). In each source group, shorter names
// usually mean simpler foods. Skip the USDA programme note in that length
// because it describes the dataset; other qualifiers still count. Break
// length ties by source, name and id.
//
// compact adds that last kind of match. Removing characters from every name
// costs about 20 ms on the 16,000-row catalogue, so searchNutritionFoods asks
// for it only when the plain search came back short; since those matches rank
// last, a full plain page could not have held one anyway.
//
// Rows with the same normalized_name collapse to the preferred source with
// ROW_NUMBER() before the LIMIT, so USDA and Canadian copies of "Banana, raw"
// do not fill two of the 20 slots. My foods and recipe rows are exempt so an
// own food is never hidden behind a database row of the same name.
func nutritionSearchSQL(gramScalable, compact bool) string {
	extra, compactTest := "", ""
	if gramScalable {
		extra = gramScalableSQL
	}
	if compact {
		compactTest = ` OR ` + compactNameSQL + ` LIKE '%' || ?2 || '%' ESCAPE '\'`
	}
	return `WITH hit AS (
 SELECT ` + nutritionFoodColumns + `,
 CASE
  WHEN normalized_name = ?3 THEN 0
  WHEN normalized_name LIKE ?1 || ',%' ESCAPE '\' OR normalized_name LIKE ?1 || ' %' ESCAPE '\'
   OR normalized_name = ?3 || 's' OR normalized_name LIKE ?1 || 's,%' ESCAPE '\' OR normalized_name LIKE ?1 || 's %' ESCAPE '\' THEN 1
  WHEN normalized_name LIKE ?1 || '%' ESCAPE '\' THEN 2
  WHEN normalized_name LIKE '% ' || ?1 || '%' ESCAPE '\' OR normalized_name LIKE '%-' || ?1 || '%' ESCAPE '\' THEN 3
  WHEN normalized_name LIKE '%' || ?1 || '%' ESCAPE '\' THEN 4
  ELSE 5 END AS tier,
 ` + sourceRankSQL + ` AS src
 FROM nutrition_foods
 WHERE superseded_at IS NULL AND archived_at IS NULL
 AND (normalized_name LIKE '%' || ?1 || '%' ESCAPE '\'` + compactTest + `)` + extra + `
), ranked AS (
 SELECT *, ROW_NUMBER() OVER (
  PARTITION BY CASE WHEN provider IN ('user', 'recipe') THEN provider || ':' || provider_id ELSE normalized_name END
  ORDER BY tier, src, length(normalized_name), id) AS rn
 FROM hit
)
SELECT ` + nutritionFoodColumns + ` FROM ranked WHERE rn = 1
 ORDER BY tier, CASE src WHEN 0 THEN 0 WHEN 9 THEN 2 ELSE 1 END,
  CASE WHEN instr(',' || replace(normalized_name, ', ', ',') || ',', ',' || ?3 || ',') > 0
    OR instr(',' || replace(normalized_name, ', ', ',') || ',', ',' || ?3 || 's,') > 0 THEN 0 ELSE 1 END,
  length(replace(normalized_name, ' (includes foods for usda''s food distribution program)', '')),
  src, name, id
 LIMIT ?4`
}

// compactQuery is the query without the characters compactNameSQL removes.
func compactQuery(normalized string) string {
	return strings.NewReplacer(" ", "", "-", "", "'", "", "’", "").Replace(normalized)
}

func (r *Repository) searchNutritionFoods(normalized string, limit int, gramScalable bool) ([]models.NutritionFood, error) {
	run := func(compact bool) ([]models.NutritionFood, error) {
		rows, err := r.db.Query(nutritionSearchSQL(gramScalable, compact), escapeLike(normalized), escapeLike(compactQuery(normalized)), normalized, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanNutritionFoods(rows)
	}
	out, err := run(false)
	// A query of only spaces, hyphens or apostrophes compacts to "", and
	// LIKE '%%' would match every food.
	if err != nil || len(out) >= limit || compactQuery(normalized) == "" {
		return out, err
	}
	return run(true)
}

func scanNutritionFoods(rows *sql.Rows) ([]models.NutritionFood, error) {
	out := []models.NutritionFood{}
	for rows.Next() {
		f, err := scanNutritionFood(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SearchNutritionFoods finds current, not archived foods whose normalized
// name contains the (already normalized) query, or matches it once spaces and
// hyphens are ignored. See nutritionSearchSQL for the order. Full-text search
// (#208) can replace this one function.
func (r *Repository) SearchNutritionFoods(normalized string, limit int) ([]models.NutritionFood, error) {
	return r.searchNutritionFoods(normalized, limit, false)
}

// SearchGramScalableFoods is SearchNutritionFoods limited, before the LIMIT, to
// foods a gram row can be scaled from (see gramScalableSQL).
func (r *Repository) SearchGramScalableFoods(normalized string, limit int) ([]models.NutritionFood, error) {
	return r.searchNutritionFoods(normalized, limit, true)
}

// GramScalableFoodsByName returns the current gram-scalable foods whose
// normalized name is exactly one of names, best source first. The photo match
// asks for exact names directly: a search page of 20 can hold none of them
// (GYST-194).
func (r *Repository) GramScalableFoodsByName(names []string) ([]models.NutritionFood, error) {
	if len(names) == 0 {
		return nil, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	args := make([]any, len(names))
	for i, n := range names {
		args[i] = n
	}
	rows, err := r.db.Query(`SELECT `+nutritionFoodColumns+` FROM nutrition_foods
 WHERE superseded_at IS NULL AND archived_at IS NULL AND normalized_name IN (`+marks+`)`+gramScalableSQL+`
 ORDER BY `+sourceRankSQL+`, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNutritionFoods(rows)
}

func sameFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// sameNutritionFood compares everything a version stores except identity and
// timestamps.
func sameNutritionFood(a, b models.NutritionFood) bool {
	return a.Name == b.Name && a.Brand == b.Brand && a.NormalizedName == b.NormalizedName && a.Basis == b.Basis &&
		a.ServingLabel == b.ServingLabel && sameFloat(a.ServingGrams, b.ServingGrams) &&
		sameFloat(a.Kcal, b.Kcal) && sameFloat(a.ProteinG, b.ProteinG) && sameFloat(a.CarbsG, b.CarbsG) &&
		sameFloat(a.FatG, b.FatG) && sameFloat(a.FiberG, b.FiberG) &&
		a.DataProvenance == b.DataProvenance && a.DatasetVersion == b.DatasetVersion
}

// UpsertNutritionFoodVersion makes f the current version of its
// (provider, provider_id) food, in one transaction. If the current row already
// has the same content it is returned unchanged. Otherwise the current row is
// marked superseded at `at` and f is inserted as the next version. f.ID,
// Version and the timestamps are ignored.
func (r *Repository) UpsertNutritionFoodVersion(ctx context.Context, f models.NutritionFood, at string) (models.NutritionFood, error) {
	var out models.NutritionFood
	err := r.immediateTx(ctx, func(conn *sql.Conn) (err error) {
		out, err = upsertNutritionFoodTx(ctx, conn, f, at)
		return err
	})
	return out, err
}

func upsertNutritionFoodTx(ctx context.Context, conn *sql.Conn, f models.NutritionFood, at string) (models.NutritionFood, error) {
	cur, err := scanNutritionFood(conn.QueryRowContext(ctx, `SELECT `+nutritionFoodColumns+` FROM nutrition_foods
 WHERE provider = ? AND provider_id = ? AND superseded_at IS NULL`, f.Provider, f.ProviderID))
	version := int64(1)
	switch {
	case err == nil:
		if sameNutritionFood(cur, f) {
			return cur, nil
		}
		version = cur.Version + 1
		if _, err := conn.ExecContext(ctx, `UPDATE nutrition_foods SET superseded_at = ? WHERE id = ? AND superseded_at IS NULL`, at, cur.ID); err != nil {
			return cur, err
		}
	case errors.Is(err, sql.ErrNoRows):
	default:
		return cur, err
	}
	return insertNutritionFoodTx(ctx, conn, f, version, at, cur)
}

// insertNutritionFoodTx writes f as the given version and reads it back. cur is
// returned with the error so callers keep their existing failure behaviour.
func insertNutritionFoodTx(ctx context.Context, conn *sql.Conn, f models.NutritionFood, version int64, at string, cur models.NutritionFood) (models.NutritionFood, error) {
	res, err := conn.ExecContext(ctx, `INSERT INTO nutrition_foods (provider, provider_id, version, name, brand, normalized_name, basis, serving_label, serving_grams,
 kcal, protein_g, carbs_g, fat_g, fiber_g, data_provenance, dataset_version, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.Provider, f.ProviderID, version, f.Name, f.Brand, f.NormalizedName, f.Basis, f.ServingLabel, f.ServingGrams,
		f.Kcal, f.ProteinG, f.CarbsG, f.FatG, f.FiberG, f.DataProvenance, f.DatasetVersion, at)
	if err != nil {
		return cur, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return cur, err
	}
	return scanNutritionFood(conn.QueryRowContext(ctx, `SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE id = ?`, id))
}

// DiaryItemInsert is one snapshotted item for CreateMealWithItems.
type DiaryItemInsert struct {
	FoodID, FoodVersion               *int64
	Name, Unit                        string
	Amount                            float64
	Grams                             *float64
	QuantityProvenance, NutritionProv string
	Nutrients                         models.Nutrients
	AIEstGrams                        *float64 // camera estimate snapshot (#211); nil otherwise
	// AIEst holds the AI's own nutrients at its estimated grams (GYST-179),
	// written once here and never by a later edit. nil when it gave none.
	AIEst *models.Nutrients
	// AIKept is the per-value decision made at confirmation (GYST-195); the
	// zero value writes four NULLs.
	AIKept models.AIKept
	// Mirror, when set, is the My food's catalogue version this item points at:
	// it is made current inside the meal's transaction and FoodID, FoodVersion
	// and NutritionProv are taken from it (GYST-181).
	Mirror *models.NutritionFood
}

// DiaryMealInsert is the meal row for CreateMealWithItems.
type DiaryMealInsert struct {
	LocalDate, MealSlot, CreatedVia, IdempotencyKey, CreatedAt string
}

// CreateMealWithItems inserts a meal and its items in one transaction. A meal
// whose idempotency_key already exists is not inserted again: created is false,
// mealID is the existing meal and no item is written. itemIDs are the meal's
// item ids either way.
func (r *Repository) CreateMealWithItems(ctx context.Context, m DiaryMealInsert, items []DiaryItemInsert) (mealID int64, itemIDs []int64, created bool, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		e := conn.QueryRowContext(ctx, `INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at)
 VALUES (?, ?, ?, ?, ?) ON CONFLICT(idempotency_key) DO NOTHING RETURNING id`,
			m.LocalDate, m.MealSlot, m.CreatedVia, m.IdempotencyKey, m.CreatedAt).Scan(&mealID)
		switch {
		case errors.Is(e, sql.ErrNoRows):
			if e := conn.QueryRowContext(ctx, `SELECT id FROM nutrition_meals WHERE idempotency_key = ?`, m.IdempotencyKey).Scan(&mealID); e != nil {
				return e
			}
			return collectItemIDs(ctx, conn, mealID, &itemIDs)
		case e != nil:
			return e
		}
		created = true
		for _, it := range items {
			if it.Mirror != nil {
				food, e := upsertNutritionFoodTx(ctx, conn, *it.Mirror, m.CreatedAt)
				if e != nil {
					return e
				}
				id, ver := food.ID, food.Version
				it.FoodID, it.FoodVersion, it.NutritionProv = &id, &ver, food.DataProvenance
			}
			var est models.Nutrients
			if it.AIEst != nil {
				est = *it.AIEst
			}
			if _, e := conn.ExecContext(ctx, `INSERT INTO nutrition_meal_items (meal_id, food_id, food_version, name, unit, amount, grams,
 quantity_provenance, nutrition_provenance, kcal, protein_g, carbs_g, fat_g, fiber_g, ai_est_grams,
 ai_est_kcal, ai_est_protein_g, ai_est_carbs_g, ai_est_fat_g, ai_kept_kcal, ai_kept_protein_g, ai_kept_carbs_g, ai_kept_fat_g, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				mealID, it.FoodID, it.FoodVersion, it.Name, it.Unit, it.Amount, it.Grams, it.QuantityProvenance, it.NutritionProv,
				it.Nutrients.Kcal, it.Nutrients.ProteinG, it.Nutrients.CarbsG, it.Nutrients.FatG, it.Nutrients.FiberG, it.AIEstGrams,
				est.Kcal, est.ProteinG, est.CarbsG, est.FatG, it.AIKept.Kcal, it.AIKept.ProteinG, it.AIKept.CarbsG, it.AIKept.FatG, m.CreatedAt); e != nil {
				return e
			}
		}
		return collectItemIDs(ctx, conn, mealID, &itemIDs)
	})
	return mealID, itemIDs, created, err
}

// CreateMealWithMirroredFood is CreateMealWithItems for a My food: in the same
// transaction, and only when the meal is new, it makes mirror the current
// catalogue version (a new version only when the content changed) and inserts
// the one item that build returns for that row. A repeated idempotency key
// writes nothing. An error from build rolls everything back.
func (r *Repository) CreateMealWithMirroredFood(ctx context.Context, m DiaryMealInsert, mirror models.NutritionFood, at string,
	build func(models.NutritionFood) (DiaryItemInsert, error)) (mealID, itemID int64, created bool, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		e := conn.QueryRowContext(ctx, `INSERT INTO nutrition_meals (local_date, meal_slot, created_via, idempotency_key, created_at)
 VALUES (?, ?, ?, ?, ?) ON CONFLICT(idempotency_key) DO NOTHING RETURNING id`,
			m.LocalDate, m.MealSlot, m.CreatedVia, m.IdempotencyKey, m.CreatedAt).Scan(&mealID)
		if errors.Is(e, sql.ErrNoRows) {
			if e := conn.QueryRowContext(ctx, `SELECT id FROM nutrition_meals WHERE idempotency_key = ?`, m.IdempotencyKey).Scan(&mealID); e != nil {
				return e
			}
			var ids []int64
			if e := collectItemIDs(ctx, conn, mealID, &ids); e != nil {
				return e
			}
			if len(ids) > 0 {
				itemID = ids[0]
			}
			return nil
		} else if e != nil {
			return e
		}
		created = true
		food, e := upsertNutritionFoodTx(ctx, conn, mirror, at)
		if e != nil {
			return e
		}
		it, e := build(food)
		if e != nil {
			return e
		}
		res, e := conn.ExecContext(ctx, `INSERT INTO nutrition_meal_items (meal_id, food_id, food_version, name, unit, amount, grams,
 quantity_provenance, nutrition_provenance, kcal, protein_g, carbs_g, fat_g, fiber_g, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			mealID, it.FoodID, it.FoodVersion, it.Name, it.Unit, it.Amount, it.Grams, it.QuantityProvenance, it.NutritionProv,
			it.Nutrients.Kcal, it.Nutrients.ProteinG, it.Nutrients.CarbsG, it.Nutrients.FatG, it.Nutrients.FiberG, m.CreatedAt)
		if e != nil {
			return e
		}
		itemID, e = res.LastInsertId()
		return e
	})
	return mealID, itemID, created, err
}

func collectItemIDs(ctx context.Context, conn *sql.Conn, mealID int64, out *[]int64) error {
	rows, err := conn.QueryContext(ctx, `SELECT id FROM nutrition_meal_items WHERE meal_id = ? ORDER BY id`, mealID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		*out = append(*out, id)
	}
	return rows.Err()
}

const diaryItemSelect = `SELECT i.id, i.meal_id, m.meal_slot, m.local_date, i.food_id, i.food_version, i.name, i.unit, i.amount, i.grams,
 i.quantity_provenance, i.nutrition_provenance, i.kcal, i.protein_g, i.carbs_g, i.fat_g, i.fiber_g, i.created_at, i.archived_at, m.archived_at, i.ai_est_grams, i.ai_est_kcal, i.ai_est_protein_g, i.ai_est_carbs_g, i.ai_est_fat_g, i.ai_kept_kcal, i.ai_kept_protein_g, i.ai_kept_carbs_g, i.ai_kept_fat_g, m.created_via, f.data_provenance, f.dataset_version
 FROM nutrition_meal_items i JOIN nutrition_meals m ON m.id = i.meal_id LEFT JOIN nutrition_foods f ON f.id = i.food_id AND f.version = i.food_version`

func scanDiaryItem(row scanner) (models.DiaryItem, error) {
	var it models.DiaryItem
	var archived, mealArchived, fprov, fmask sql.NullString
	err := row.Scan(&it.ID, &it.MealID, &it.MealSlot, &it.LocalDate, &it.FoodID, &it.FoodVersion, &it.Name, &it.Unit, &it.Amount, &it.Grams,
		&it.QuantityProvenance, &it.NutritionProvenance, &it.Kcal, &it.ProteinG, &it.CarbsG, &it.FatG, &it.FiberG, &it.CreatedAt, &archived, &mealArchived, &it.AIEstGrams, &it.AIEstKcal, &it.AIEstProteinG, &it.AIEstCarbsG, &it.AIEstFatG, &it.AIKept.Kcal, &it.AIKept.ProteinG, &it.AIKept.CarbsG, &it.AIKept.FatG, &it.CreatedVia, &fprov, &fmask)
	it.Link = foodLink(fprov, fmask)
	it.ArchivedAt = archived.String
	if it.ArchivedAt == "" {
		it.ArchivedAt = mealArchived.String // an item of an archived meal is not live
	}
	return it, err
}

// GetDiaryItem returns one item (live or archived) with its meal's slot and date.
func (r *Repository) GetDiaryItem(id int64) (models.DiaryItem, error) {
	return scanDiaryItem(r.db.QueryRow(diaryItemSelect+` WHERE i.id = ?`, id))
}

// ListDiaryItems returns the live items of a local day, oldest first.
func (r *Repository) ListDiaryItems(date string) ([]models.DiaryItem, error) {
	rows, err := r.db.Query(diaryItemSelect+` WHERE m.local_date = ? AND i.archived_at IS NULL AND m.archived_at IS NULL ORDER BY i.id`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.DiaryItem{}
	for rows.Next() {
		it, err := scanDiaryItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// UpdateDiaryItemAmount rewrites a live item's quantity and snapshot nutrients.
// A missing or archived item is ErrDiaryItemState.
func (r *Repository) UpdateDiaryItemAmount(id int64, amount float64, grams *float64, n models.Nutrients) error {
	res, err := r.db.Exec(`UPDATE nutrition_meal_items SET amount = ?, grams = ?, kcal = ?, protein_g = ?, carbs_g = ?, fat_g = ?, fiber_g = ?
 WHERE id = ? AND archived_at IS NULL`, amount, grams, n.Kcal, n.ProteinG, n.CarbsG, n.FatG, n.FiberG, id)
	return oneRow(res, err)
}

// ArchiveDiaryItem sets archived_at on a live item.
func (r *Repository) ArchiveDiaryItem(id int64, at string) error {
	res, err := r.db.Exec(`UPDATE nutrition_meal_items SET archived_at = ? WHERE id = ? AND archived_at IS NULL`, at, id)
	return oneRow(res, err)
}

// RestoreDiaryItem clears archived_at on an archived item.
func (r *Repository) RestoreDiaryItem(id int64) error {
	res, err := r.db.Exec(`UPDATE nutrition_meal_items SET archived_at = NULL WHERE id = ? AND archived_at IS NOT NULL`, id)
	return oneRow(res, err)
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrDiaryItemState
	}
	return nil
}

// AIAccuracyByWeek reports, per Monday-start week of local dates in [from, to]
// (inclusive YYYY-MM-DD), how far the saved values of live camera items are from
// the AI's own estimate (GYST-179). The saved value is the item's current row, so
// removed items and archived meals drop out. An average is nil, not 0, when no
// item that week has both numbers; each measure carries its paired count.
func (r *Repository) AIAccuracyByWeek(from, to string) ([]models.AIAccuracyWeek, error) {
	measures := [...][2]string{{"i.grams", "i.ai_est_grams"}, {"i.kcal", "i.ai_est_kcal"}, {"i.protein_g", "i.ai_est_protein_g"},
		{"i.carbs_g", "i.ai_est_carbs_g"}, {"i.fat_g", "i.ai_est_fat_g"}}
	cols := ""
	for _, m := range measures {
		d := "(" + m[0] + " - " + m[1] + ")" // NULL when either side is NULL, so AVG and COUNT skip it
		cols += ", COUNT(" + d + "), AVG(" + d + "), AVG(ABS" + d + ")"
	}
	rows, err := r.db.Query(`SELECT date(m.local_date, 'weekday 0', '-6 days') AS week_start, COUNT(*)`+cols+`
 FROM nutrition_meal_items i JOIN nutrition_meals m ON m.id = i.meal_id
 WHERE i.archived_at IS NULL AND m.archived_at IS NULL AND m.created_via = 'camera' AND i.ai_est_grams IS NOT NULL
 AND m.local_date BETWEEN ? AND ?
 GROUP BY week_start ORDER BY week_start`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.AIAccuracyWeek{}
	for rows.Next() {
		var w models.AIAccuracyWeek
		var n [5]int
		var bias, mae [5]sql.NullFloat64
		if err := rows.Scan(&w.WeekStart, &w.Items, &n[0], &bias[0], &mae[0], &n[1], &bias[1], &mae[1], &n[2], &bias[2], &mae[2],
			&n[3], &bias[3], &mae[3], &n[4], &bias[4], &mae[4]); err != nil {
			return nil, err
		}
		stat := func(i int) models.AIAccuracyStat {
			s := models.AIAccuracyStat{Paired: n[i]}
			if bias[i].Valid {
				s.Bias = &bias[i].Float64
			}
			if mae[i].Valid {
				s.MAE = &mae[i].Float64
			}
			return s
		}
		w.Grams, w.Kcal, w.ProteinG, w.CarbsG, w.FatG = stat(0), stat(1), stat(2), stat(3), stat(4)
		out = append(out, w)
	}
	return out, rows.Err()
}
