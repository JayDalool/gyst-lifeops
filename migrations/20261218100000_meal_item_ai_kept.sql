-- AI estimate labels per field (GYST-195). Additive only.
-- Stores, per value, the decision made at confirmation: 1 = the value on the row
-- is still the AI's figure, 0 = the owner typed a different one. NULL for every
-- existing row, every linked or hand-added item, every field the writer skipped
-- and every confirm from a script that does not post what it displays; the
-- reader (models.ItemEstimated) then uses the old rule. No UPDATE, no backfill.
-- Rollback: deploy the older binary and leave these columns and this file's
-- schema_migrations row in place; an older binary ignores them. Don't delete the
-- schema_migrations row on its own: re-applying would fail on the existing columns.
ALTER TABLE nutrition_meal_items ADD COLUMN ai_kept_kcal INTEGER
    CHECK (ai_kept_kcal IS NULL OR ai_kept_kcal IN (0, 1));
ALTER TABLE nutrition_meal_items ADD COLUMN ai_kept_protein_g INTEGER
    CHECK (ai_kept_protein_g IS NULL OR ai_kept_protein_g IN (0, 1));
ALTER TABLE nutrition_meal_items ADD COLUMN ai_kept_carbs_g INTEGER
    CHECK (ai_kept_carbs_g IS NULL OR ai_kept_carbs_g IN (0, 1));
ALTER TABLE nutrition_meal_items ADD COLUMN ai_kept_fat_g INTEGER
    CHECK (ai_kept_fat_g IS NULL OR ai_kept_fat_g IN (0, 1));
