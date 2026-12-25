package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// GYST-245: the one photo of a saved food, kept as a re-encoded JPEG beside the
// food (19A F2). The key is the food's identity (provider "user", provider_id
// "health_food:<id>" or "photo:<token>"), not a row id, so every version of a
// saved food shares its photo.

// Photo is one stored photo. SHA256 is the version the page was drawn from: a
// replace or remove must quote it (19A F3).
type Photo struct {
	JPEG          []byte
	Width, Height int
	SHA256        string
}

// ErrPhotoExists means the food already has a photo and the caller did not
// quote its version, so nothing was replaced.
var ErrPhotoExists = errors.New("food already has a photo")

// ErrPhotoMoved means the version the caller quoted is not the stored one.
var ErrPhotoMoved = errors.New("photo changed since the page was opened")

// ErrPhotoFoodGone means the food does not exist or is not active.
var ErrPhotoFoodGone = errors.New("food not found or not active")

// FoodPhotoVersions returns the version (sha256) of the photo of each key that
// has one, in one statement per page. The BLOB is never read here.
func (r *Repository) FoodPhotoVersions(ctx context.Context, keys []FoodKey) (map[FoodKey]string, error) {
	out := map[FoodKey]string{}
	for start := 0; start < len(keys); start += maxFoodKeysPerQuery {
		chunk := keys[start:min(start+maxFoodKeysPerQuery, len(keys))]
		marks := strings.TrimSuffix(strings.Repeat("(?, ?), ", len(chunk)), ", ")
		args := make([]any, 0, 2*len(chunk))
		for _, k := range chunk {
			args = append(args, k.Provider, k.ProviderID)
		}
		rows, err := r.db.QueryContext(ctx, `SELECT provider, provider_id, sha256 FROM nutrition_food_photos
 WHERE (provider, provider_id) IN (VALUES `+marks+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k FoodKey
			var sha string
			if err := rows.Scan(&k.Provider, &k.ProviderID, &sha); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = sha
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FoodPhoto returns the photo of key, or sql.ErrNoRows.
func (r *Repository) FoodPhoto(ctx context.Context, key FoodKey) (Photo, error) {
	var p Photo
	err := r.db.QueryRowContext(ctx, `SELECT jpeg, width, height, sha256 FROM nutrition_food_photos WHERE provider = ? AND provider_id = ?`,
		key.Provider, key.ProviderID).Scan(&p.JPEG, &p.Width, &p.Height, &p.SHA256)
	return p, err
}

// FoodIsActiveTx reports whether the food behind key exists and is in use: a My
// food with active = 1, or the current version of a saved photo food that is
// not archived.
func FoodIsActiveTx(tx *sql.Tx, key FoodKey) (bool, error) {
	var one int
	var err error
	if id, ok := strings.CutPrefix(key.ProviderID, "health_food:"); ok {
		err = tx.QueryRow(`SELECT 1 FROM health_foods WHERE id = ? AND active = 1`, id).Scan(&one)
	} else {
		err = tx.QueryRow(`SELECT 1 FROM nutrition_foods WHERE provider = 'user' AND provider_id = ? AND superseded_at IS NULL AND archived_at IS NULL`,
			key.ProviderID).Scan(&one)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// StoredPhotoVersionTx is the sha256 of key's photo on tx, or "" when none.
func StoredPhotoVersionTx(tx *sql.Tx, key FoodKey) (string, error) {
	var sha string
	err := tx.QueryRow(`SELECT sha256 FROM nutrition_food_photos WHERE provider = ? AND provider_id = ?`, key.Provider, key.ProviderID).Scan(&sha)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sha, err
}

// PutFoodPhotoTx inserts or replaces the photo of key on the caller's tx.
func PutFoodPhotoTx(tx *sql.Tx, key FoodKey, p Photo, at string) error {
	_, err := tx.Exec(`INSERT INTO nutrition_food_photos (provider, provider_id, jpeg, width, height, sha256, created_at)
 VALUES (?, ?, ?, ?, ?, ?, ?)
 ON CONFLICT(provider, provider_id) DO UPDATE SET jpeg = excluded.jpeg, width = excluded.width,
 height = excluded.height, sha256 = excluded.sha256, created_at = excluded.created_at`,
		key.Provider, key.ProviderID, p.JPEG, p.Width, p.Height, p.SHA256, at)
	return err
}

// DeleteFoodPhotoTx removes the photo of key on the caller's tx and reports
// whether one existed.
func DeleteFoodPhotoTx(tx *sql.Tx, key FoodKey) (bool, error) {
	res, err := tx.Exec(`DELETE FROM nutrition_food_photos WHERE provider = ? AND provider_id = ?`, key.Provider, key.ProviderID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
