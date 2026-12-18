package repository

import (
	"context"
	"database/sql"
	"strings"
)

// FoodKey names one food regardless of version (GYST-243): the catalogue
// identity (provider, provider_id), the same key nutrition_food_groups uses.
type FoodKey struct {
	Provider   string
	ProviderID string
}

// maxFoodKeysPerQuery keeps one statement under SQLite's bound-variable limit
// (two variables per key).
const maxFoodKeysPerQuery = 400

// upsertFoodGroupTx stores the group a food was published under. It runs for
// every food of an import batch, unchanged ones included: a re-import never
// touches an unchanged nutrition_foods row (classifyImport), so the group must
// be written beside it or foods imported before GYST-243 would stay "other".
// An empty group (the file now has none, or one too long to keep) deletes the
// food's side row, so a stale icon cannot outlive the data; the food falls back
// to "other". No nutrition_foods row is touched, so no version is made.
func upsertFoodGroupTx(ctx context.Context, conn *sql.Conn, provider, providerID, group string) error {
	if group == "" {
		_, err := conn.ExecContext(ctx, `DELETE FROM nutrition_food_groups WHERE provider = ? AND provider_id = ?`, provider, providerID)
		return err
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO nutrition_food_groups (provider, provider_id, food_group) VALUES (?, ?, ?)
 ON CONFLICT(provider, provider_id) DO UPDATE SET food_group = excluded.food_group WHERE food_group IS NOT excluded.food_group`,
		provider, providerID, group)
	return err
}

// FoodGroups returns the stored group of each key that has one, in as many
// statements as the key count needs (one for a page). A key with no group is
// absent from the map.
func (r *Repository) FoodGroups(ctx context.Context, keys []FoodKey) (map[FoodKey]string, error) {
	out := map[FoodKey]string{}
	for start := 0; start < len(keys); start += maxFoodKeysPerQuery {
		chunk := keys[start:min(start+maxFoodKeysPerQuery, len(keys))]
		marks := strings.TrimSuffix(strings.Repeat("(?, ?), ", len(chunk)), ", ")
		args := make([]any, 0, 2*len(chunk))
		for _, k := range chunk {
			args = append(args, k.Provider, k.ProviderID)
		}
		rows, err := r.db.QueryContext(ctx, `SELECT provider, provider_id, food_group FROM nutrition_food_groups
 WHERE (provider, provider_id) IN (VALUES `+marks+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k FoodKey
			var g string
			if err := rows.Scan(&k.Provider, &k.ProviderID, &g); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = g
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FoodKeysByID returns the (provider, provider_id) of each nutrition_foods id,
// any version, so a diary item pointing at an older version of an edited food
// still finds the food's group. Unknown ids are absent.
func (r *Repository) FoodKeysByID(ctx context.Context, ids []int64) (map[int64]FoodKey, error) {
	out := map[int64]FoodKey{}
	const per = 800
	for start := 0; start < len(ids); start += per {
		chunk := ids[start:min(start+per, len(ids))]
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(chunk)), ", ")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := r.db.QueryContext(ctx, `SELECT id, provider, provider_id FROM nutrition_foods WHERE id IN (`+marks+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var k FoodKey
			if err := rows.Scan(&id, &k.Provider, &k.ProviderID); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = k
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
