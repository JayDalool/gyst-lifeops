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

// connDB is what the photo helpers need from the immediate transaction's
// connection.
type connDB = *sql.Conn

// foodIsActive reports whether the food behind key exists and is in use: a My
// food with active = 1, or the current version of a saved photo food that is
// not archived.
func foodIsActive(ctx context.Context, c connDB, key FoodKey) (bool, error) {
	var one int
	var err error
	if id, ok := strings.CutPrefix(key.ProviderID, "health_food:"); ok {
		err = c.QueryRowContext(ctx, `SELECT 1 FROM health_foods WHERE id = ? AND active = 1`, id).Scan(&one)
	} else {
		err = c.QueryRowContext(ctx, `SELECT 1 FROM nutrition_foods WHERE provider = 'user' AND provider_id = ? AND superseded_at IS NULL AND archived_at IS NULL`,
			key.ProviderID).Scan(&one)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// storedPhotoVersion is the sha256 of key's photo on c, or "" when none.
func storedPhotoVersion(ctx context.Context, c connDB, key FoodKey) (string, error) {
	var sha string
	err := c.QueryRowContext(ctx, `SELECT sha256 FROM nutrition_food_photos WHERE provider = ? AND provider_id = ?`, key.Provider, key.ProviderID).Scan(&sha)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sha, err
}

// deleteFoodPhoto removes the photo of key on c and reports whether one existed.
func deleteFoodPhoto(ctx context.Context, c connDB, key FoodKey) (bool, error) {
	res, err := c.ExecContext(ctx, `DELETE FROM nutrition_food_photos WHERE provider = ? AND provider_id = ?`, key.Provider, key.ProviderID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// insertAudit writes one audit row on c, in the caller's transaction.
func insertAudit(ctx context.Context, c connDB, e AuditEvent) error {
	_, err := c.ExecContext(ctx, `INSERT INTO audit_events
		(at, actor_type, actor_ref, ingress, action, target_ref, outcome, detail, request_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At, e.ActorType, e.ActorRef, e.Ingress, e.Action, e.TargetRef, e.Outcome, e.Detail, e.RequestID)
	return err
}

// SetFoodPhoto keeps p as the photo of key in one BEGIN IMMEDIATE transaction
// (plan step 4: a read then a write must not lose a lock upgrade, which is a
// 500 on a busy database). The food must be active; with a photo already
// stored, replaceSHA must quote it. The audit row commits with the photo; a
// failed audit rolls the photo back.
func (r *Repository) SetFoodPhoto(ctx context.Context, key FoodKey, p Photo, replaceSHA, at string, audit PhotoRemovedAudit) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		if ok, err := foodIsActive(ctx, conn, key); err != nil {
			return err
		} else if !ok {
			return ErrPhotoFoodGone
		}
		stored, err := storedPhotoVersion(ctx, conn, key)
		if err != nil {
			return err
		}
		switch {
		case stored == "":
		case replaceSHA == "":
			return ErrPhotoExists
		case replaceSHA != stored:
			return ErrPhotoMoved
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO nutrition_food_photos (provider, provider_id, jpeg, width, height, sha256, created_at)
 VALUES (?, ?, ?, ?, ?, ?, ?)
 ON CONFLICT(provider, provider_id) DO UPDATE SET jpeg = excluded.jpeg, width = excluded.width,
 height = excluded.height, sha256 = excluded.sha256, created_at = excluded.created_at`,
			key.Provider, key.ProviderID, p.JPEG, p.Width, p.Height, p.SHA256, at); err != nil {
			return err
		}
		e, err := audit()
		if err != nil {
			return err
		}
		return insertAudit(ctx, conn, e)
	})
}

// RemoveFoodPhoto deletes the photo of key when sha is its stored version, in
// one BEGIN IMMEDIATE transaction with its audit row. No photo is
// sql.ErrNoRows; a different version is ErrPhotoMoved.
func (r *Repository) RemoveFoodPhoto(ctx context.Context, key FoodKey, sha string, audit PhotoRemovedAudit) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		stored, err := storedPhotoVersion(ctx, conn, key)
		if err != nil {
			return err
		}
		if stored == "" {
			return sql.ErrNoRows
		}
		if stored != sha {
			return ErrPhotoMoved
		}
		if _, err := deleteFoodPhoto(ctx, conn, key); err != nil {
			return err
		}
		e, err := audit()
		if err != nil {
			return err
		}
		return insertAudit(ctx, conn, e)
	})
}
