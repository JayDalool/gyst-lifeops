-- My foods: optional serving weight in grams (GYST-181). Additive only.
-- NULL means unknown, never zero; no backfill, nothing is guessed from the
-- serving text, so every food saved before this keeps its values and has no weight.
-- REAL affinity stores numeric text '30' as 30.0 (accepted); nonnumeric text, ''
-- and blobs fail the CHECK.
-- Rollback: deploy the older binary and leave this column and this file's
-- schema_migrations row in place; the older binary ignores the column and its
-- explicit-column UPDATE leaves the weight alone. Dropping the column is only
-- done by restoring the verified pre-migration backup (docs/runbooks/restore.md)
-- with writers stopped, and Jay runs that. Don't delete the schema_migrations row
-- on its own: re-applying would fail on the existing column.
ALTER TABLE health_foods ADD COLUMN serving_grams REAL
    CHECK (serving_grams IS NULL OR (typeof(serving_grams) = 'real' AND serving_grams BETWEEN 1 AND 5000));
