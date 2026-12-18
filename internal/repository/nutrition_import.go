package repository

import (
	"context"
	"database/sql"
	"errors"

	"lifeops-tracker/internal/models"
)

// Bulk catalogue import (GYST-194). The importer in internal/foodimport calls
// these. Rows are never deleted or edited: a changed food gets the next
// version, and a food missing from a newer file is only archived.

// FoodImportCounts is what one import did, or, for a dry run, would do.
type FoodImportCounts struct {
	Inserted  int // no current row: version 1
	Versioned int // a current row differed (or was archived): next version
	Unchanged int
}

// foodRowQuerier is *sql.DB for the read-only dry run and *sql.Conn inside a
// write transaction, so both count with the same code.
type foodRowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type importAction int

const (
	importUnchanged importAction = iota
	importInsert
	importVersion
)

// classifyImport decides what importing f would do. An archived current row is
// brought back by a new version, so a food that returns in a later release is
// searchable again.
func classifyImport(ctx context.Context, q foodRowQuerier, f models.NutritionFood) (importAction, models.NutritionFood, error) {
	cur, err := scanNutritionFood(q.QueryRowContext(ctx, `SELECT `+nutritionFoodColumns+` FROM nutrition_foods
 WHERE provider = ? AND provider_id = ? AND superseded_at IS NULL`, f.Provider, f.ProviderID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return importInsert, cur, nil
	case err != nil:
		return importUnchanged, cur, err
	case sameNutritionFood(cur, f) && cur.ArchivedAt == "":
		return importUnchanged, cur, nil
	}
	return importVersion, cur, nil
}

// PlanNutritionFoodImport counts what ApplyNutritionFoodBatch would do and
// writes nothing. Use it on a read-only connection.
func (r *Repository) PlanNutritionFoodImport(ctx context.Context, foods []models.NutritionFood) (FoodImportCounts, error) {
	var c FoodImportCounts
	for _, f := range foods {
		action, _, err := classifyImport(ctx, r.db, f)
		if err != nil {
			return c, err
		}
		c.add(action)
	}
	return c, nil
}

func (c *FoodImportCounts) add(a importAction) {
	switch a {
	case importInsert:
		c.Inserted++
	case importVersion:
		c.Versioned++
	default:
		c.Unchanged++
	}
}

// ApplyNutritionFoodBatch imports foods in one write transaction: a short one,
// so the live server's writes (busy_timeout 5 s) are not held up. at is the
// run's single instant.
func (r *Repository) ApplyNutritionFoodBatch(ctx context.Context, foods []models.NutritionFood, at string) (FoodImportCounts, error) {
	var c FoodImportCounts
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		c = FoodImportCounts{} // a retried closure must not double count
		for _, f := range foods {
			action, cur, err := classifyImport(ctx, conn, f)
			if err != nil {
				return err
			}
			c.add(action)
			// Every food of the batch, unchanged ones too (GYST-243).
			if err := upsertFoodGroupTx(ctx, conn, f.Provider, f.ProviderID, f.FoodGroup); err != nil {
				return err
			}
			switch action {
			case importInsert:
				if _, err := insertNutritionFoodTx(ctx, conn, f, 1, at, cur); err != nil {
					return err
				}
			case importVersion:
				if _, err := conn.ExecContext(ctx, `UPDATE nutrition_foods SET superseded_at = ? WHERE id = ? AND superseded_at IS NULL`, at, cur.ID); err != nil {
					return err
				}
				if _, err := insertNutritionFoodTx(ctx, conn, f, cur.Version+1, at, cur); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return c, err
}

// FamilyFood is one current, not archived row of a dataset family.
type FamilyFood struct {
	ID         int64
	ProviderID string
}

// CurrentFamilyFoods lists the current, not archived rows of one provider whose
// dataset_version starts with prefix (one dataset family: every release of it).
// Other families, user rows and recipe rows are never in the list.
func (r *Repository) CurrentFamilyFoods(ctx context.Context, provider, prefix string) ([]FamilyFood, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, provider_id FROM nutrition_foods
 WHERE provider = ? AND dataset_version LIKE ? ESCAPE '\' AND superseded_at IS NULL AND archived_at IS NULL ORDER BY id`,
		provider, escapeLike(prefix)+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FamilyFood
	for rows.Next() {
		var f FamilyFood
		if err := rows.Scan(&f.ID, &f.ProviderID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ArchiveNutritionFoods sets archived_at on the given current rows, 500 per
// transaction. Nothing else about a row changes, so diary items that point at
// it keep their name and nutrients. A row already archived or superseded is
// left alone.
func (r *Repository) ArchiveNutritionFoods(ctx context.Context, ids []int64, at string) (int, error) {
	const batch = 500
	archived := 0
	for start := 0; start < len(ids); start += batch {
		end := min(start+batch, len(ids))
		var n int
		err := r.immediateTx(ctx, func(conn *sql.Conn) error {
			n = 0
			for _, id := range ids[start:end] {
				res, err := conn.ExecContext(ctx, `UPDATE nutrition_foods SET archived_at = ? WHERE id = ? AND superseded_at IS NULL AND archived_at IS NULL`, at, id)
				if err != nil {
					return err
				}
				changed, err := res.RowsAffected()
				if err != nil {
					return err
				}
				n += int(changed)
			}
			return nil
		})
		if err != nil {
			return archived, err
		}
		archived += n
	}
	return archived, nil
}

// MigrationApplied reports whether a migration file is recorded as applied.
// A database that never had migrations has no schema_migrations table: that is
// "not applied", not an error.
func (r *Repository) MigrationApplied(ctx context.Context, filename string) (bool, error) {
	var present int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&present); err != nil || present == 0 {
		return false, err
	}
	var applied int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE filename = ?`, filename).Scan(&applied); err != nil {
		return false, err
	}
	return applied > 0, nil
}
