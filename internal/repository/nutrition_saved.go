package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"lifeops-tracker/internal/models"
)

// Saved foods: the owner's own catalogue rows made from a photo review
// (provider "user", provider_id "photo:..."). This file reads and edits them;
// nothing here creates one (GYST-241, part A of GYST-236). Rows stay immutable:
// an edit inserts the next version, and nothing is ever deleted.

// ErrSavedFoodMoved means the page the owner posted from is out of date: the
// food has a newer version, or it was made Inactive or Active in another tab.
var ErrSavedFoodMoved = errors.New("saved food changed since the page was opened")

// ErrSavedFoodNameTaken means another active food already has that name.
var ErrSavedFoodNameTaken = errors.New("another food already has that name")

const savedFoodWhere = ` provider = 'user' AND provider_id LIKE 'photo:%' `

// GetSavedFood returns the saved food row with this id (any version), or
// sql.ErrNoRows for any other row: a database food, a My foods mirror or an id
// that does not exist. The edit page must never open those (GYST-236 B12).
func (r *Repository) GetSavedFood(id int64) (models.NutritionFood, error) {
	return scanNutritionFood(r.db.QueryRow(`SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE id = ? AND`+savedFoodWhere, id))
}

// CurrentSavedFood returns the current version of the saved food that the row
// with this id belongs to (same provider_id), or sql.ErrNoRows when there is
// none. A stale edit page uses it to send the owner to the live version.
func (r *Repository) CurrentSavedFood(id int64) (models.NutritionFood, error) {
	return scanNutritionFood(r.db.QueryRow(`SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE superseded_at IS NULL AND`+savedFoodWhere+
		`AND provider_id = (SELECT provider_id FROM nutrition_foods WHERE id = ? AND`+savedFoodWhere+`)`, id))
}

// ListSavedFoods returns the current version of every saved food, archived
// ones included (the list shows them as inactive), by name.
func (r *Repository) ListSavedFoods() ([]models.NutritionFood, error) {
	rows, err := r.db.Query(`SELECT ` + nutritionFoodColumns + ` FROM nutrition_foods WHERE superseded_at IS NULL AND` + savedFoodWhere +
		`ORDER BY archived_at IS NOT NULL, normalized_name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanNutritionFoods(rows)
}

// SavedFoodWrite is one edit of a saved food. ID and Version are the row the
// page showed and WasArchived its Status; the write is refused with
// ErrSavedFoodMoved unless that row is still the current one in that state.
type SavedFoodWrite struct {
	ID, Version    int64
	WasArchived    bool
	Name           string
	NormalizedName string
	Nutrients      models.Nutrients
	Provenance     string
	Mask           string
	Archived       bool // the Status the owner chose
	NewVersion     bool // name or a value changed
	CheckName      bool // a rename, or Inactive made Active
	// AuditPhotoRemoved, when set, writes the audit row of a photo that Inactive
	// deleted inside the same transaction (GYST-245): a failure rolls it all back.
	AuditPhotoRemoved PhotoRemovedAudit
}

// foodNameKey mirrors services.NormalizeFoodName (the repository cannot import
// services): lower case, single spaces.
func foodNameKey(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// UpdateSavedFood applies w in one immediate transaction and returns the
// current row afterwards. A name or value change supersedes the row and
// inserts the next version; a Status change alone only sets or clears
// archived_at on the current row (the one column the table lets change); no
// change writes nothing. A new version carries archived_at from the chosen
// Status, so editing an Inactive food never brings it back into use.
func (r *Repository) UpdateSavedFood(ctx context.Context, w SavedFoodWrite, at string) (models.NutritionFood, error) {
	var out models.NutritionFood
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		cur, err := scanNutritionFood(conn.QueryRowContext(ctx, `SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE id = ? AND`+savedFoodWhere, w.ID))
		if err != nil {
			return err
		}
		if cur.SupersededAt != "" || cur.Version != w.Version || (cur.ArchivedAt != "") != w.WasArchived {
			return ErrSavedFoodMoved
		}
		out = cur
		if w.CheckName {
			taken, err := nameTakenTx(ctx, conn, w.NormalizedName, cur.ProviderID)
			if err != nil {
				return err
			}
			if taken {
				return ErrSavedFoodNameTaken
			}
		}
		statusChanged := w.Archived != w.WasArchived
		archivedAt := cur.ArchivedAt
		switch {
		case !w.Archived:
			archivedAt = ""
		case cur.ArchivedAt == "":
			archivedAt = at
		}
		// Inactive deletes the photo for good, in the same transaction; Active
		// again restores nothing (GYST-245, Jay's answer Q1). Both branches below
		// archive, so it is done once here.
		if archivedAt != "" && cur.ArchivedAt == "" {
			res, err := conn.ExecContext(ctx, `DELETE FROM nutrition_food_photos WHERE provider = 'user' AND provider_id = ?`, cur.ProviderID)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 && w.AuditPhotoRemoved != nil {
				e, err := w.AuditPhotoRemoved()
				if err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `INSERT INTO audit_events
		(at, actor_type, actor_ref, ingress, action, target_ref, outcome, detail, request_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					e.At, e.ActorType, e.ActorRef, e.Ingress, e.Action, e.TargetRef, e.Outcome, e.Detail, e.RequestID); err != nil {
					return err
				}
			}
		}
		if !w.NewVersion {
			if !statusChanged {
				return nil
			}
			var v any
			if archivedAt != "" {
				v = archivedAt
			}
			if _, err := conn.ExecContext(ctx, `UPDATE nutrition_foods SET archived_at = ? WHERE id = ?`, v, cur.ID); err != nil {
				return err
			}
			out, err = scanNutritionFood(conn.QueryRowContext(ctx, `SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE id = ?`, cur.ID))
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE nutrition_foods SET superseded_at = ? WHERE id = ? AND superseded_at IS NULL`, at, cur.ID); err != nil {
			return err
		}
		n := w.Nutrients
		var arch any
		if archivedAt != "" {
			arch = archivedAt
		}
		res, err := conn.ExecContext(ctx, `INSERT INTO nutrition_foods (provider, provider_id, version, name, brand, normalized_name, basis, serving_label, serving_grams,
 kcal, protein_g, carbs_g, fat_g, fiber_g, data_provenance, dataset_version, created_at, archived_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			cur.Provider, cur.ProviderID, cur.Version+1, w.Name, cur.Brand, w.NormalizedName, cur.Basis, cur.ServingLabel, cur.ServingGrams,
			n.Kcal, n.ProteinG, n.CarbsG, n.FatG, n.FiberG, w.Provenance, w.Mask, at, arch)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		out, err = scanNutritionFood(conn.QueryRowContext(ctx, `SELECT `+nutritionFoodColumns+` FROM nutrition_foods WHERE id = ?`, id))
		return err
	})
	return out, err
}

// nameTakenTx reports whether an active My food, another current saved food or
// any current catalogue food already has this normalised name. A My foods
// mirror row is not asked: its My food (health_foods) is.
func nameTakenTx(ctx context.Context, conn *sql.Conn, normalized, ownProviderID string) (bool, error) {
	var one int
	err := conn.QueryRowContext(ctx, `SELECT 1 FROM nutrition_foods WHERE superseded_at IS NULL AND archived_at IS NULL AND normalized_name = ?
 AND NOT (provider = 'user' AND provider_id LIKE 'health\_food:%' ESCAPE '\') AND NOT (provider = 'user' AND provider_id = ?) LIMIT 1`,
		normalized, ownProviderID).Scan(&one)
	switch {
	case err == nil:
		return true, nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	rows, err := conn.QueryContext(ctx, `SELECT name FROM health_foods WHERE active = 1`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
		if foodNameKey(n) == normalized {
			return true, nil
		}
	}
	return false, rows.Err()
}
