-- GYST-243: the group each catalogue food was published under, beside the food
-- and not in nutrition_foods (that table is immutable and versioned; a group
-- change must not mint a new food version, and an unchanged food is never
-- touched by a re-import). Additive only.
-- Rollback: deploy the older binary and leave this table and this file's
-- schema_migrations row in place. An older binary never reads it. Don't delete
-- the schema_migrations row on its own: re-applying would fail on the table.
--
-- Keyed by food (provider, provider_id), not by version, so every version of a
-- food and every diary item pointing at an older version shows the same icon.
-- food_group is stored as published ("fdc:Sweets", "fndds:Yogurt, Greek",
-- "cnf:19") so a change of the group-to-category mapping needs no re-import.
CREATE TABLE nutrition_food_groups (
    provider TEXT NOT NULL CHECK (provider IN ('user', 'usda_fdc', 'cnf', 'off', 'recipe')),
    provider_id TEXT NOT NULL CHECK (length(provider_id) BETWEEN 1 AND 120),
    food_group TEXT NOT NULL CHECK (length(food_group) BETWEEN 1 AND 120),
    PRIMARY KEY (provider, provider_id)
) WITHOUT ROWID;
