-- GYST-245: one photo per saved food (typed My foods and Saved from photos),
-- kept as a re-encoded JPEG in the main database so backups include it
-- (19A F2). Additive: a new table and one trigger; health_foods,
-- nutrition_foods and nutrition_meal_items are unchanged.
-- Rollback: an older binary ignores the table. To remove it by hand:
-- DROP TRIGGER trg_health_foods_delete_photo; DROP TABLE nutrition_food_photos;
-- DELETE FROM schema_migrations WHERE filename = this file.
CREATE TABLE nutrition_food_photos (
    provider TEXT NOT NULL CHECK (provider = 'user'),
    -- 'health_food:<id>' (a My food) or 'photo:<token>' (a saved photo food).
    -- The GLOB pair keeps the id digits-only and a photo id free of '/'.
    provider_id TEXT NOT NULL CHECK (length(provider_id) BETWEEN 1 AND 120 AND (
        (provider_id GLOB 'health_food:[1-9]*' AND substr(provider_id, 13) NOT GLOB '*[^0-9]*')
        OR (provider_id GLOB 'photo:?*' AND provider_id NOT GLOB '*/*'))),
    jpeg BLOB NOT NULL CHECK (length(jpeg) BETWEEN 1 AND 250000 AND substr(jpeg, 1, 3) = X'FFD8FF'),
    width INTEGER NOT NULL CHECK (width BETWEEN 1 AND 800),
    height INTEGER NOT NULL CHECK (height BETWEEN 1 AND 800),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    created_at TEXT NOT NULL,
    PRIMARY KEY (provider, provider_id)
) WITHOUT ROWID;

-- A My food that is deleted takes its photo with it (c4).
CREATE TRIGGER trg_health_foods_delete_photo AFTER DELETE ON health_foods
BEGIN
    DELETE FROM nutrition_food_photos WHERE provider = 'user' AND provider_id = 'health_food:' || OLD.id;
END;
