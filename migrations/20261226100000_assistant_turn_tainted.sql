-- Per-reply taint flag for the Secretary chat (GYST-337, S11). Additive only.
-- tainted: 1 when the turn that wrote this reply read outside text (a calendar
--   title, an untrusted result, or history that did), 0 when it did not. NULL
--   means unknown (rows from before this migration) and is read as 1 in SQL, so
--   an old chat stays tainted until Clear (the only thing that removes those rows' NULL flag).
-- Rollback: an older binary ignores the column. To undo:
--   ALTER TABLE assistant_turns DROP COLUMN tainted;
--   then delete this file's row from schema_migrations.
ALTER TABLE assistant_turns ADD COLUMN tainted INTEGER CHECK (tainted IS NULL OR tainted IN (0, 1));
