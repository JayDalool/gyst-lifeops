-- Secretary on/off switch (GYST-256, Issue #349). Additive only.
-- One row at most. A missing row or enabled = 0 means off, so a fresh database,
-- a restored backup and a deleted row all leave the Secretary disabled. It is
-- read before every AI request. Only Settings writes it, with Jay's password.
-- Rollback: DROP TABLE secretary_switch; then remove this file's row from
-- schema_migrations. An older binary ignores the table.
CREATE TABLE secretary_switch (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    updated_at TEXT NOT NULL CHECK (length(updated_at) = 30)
);
