-- Secretary proposals and their Confirm step (GYST-269). Additive only.
-- One row per thing the Secretary proposed. Nothing exists until Jay taps Confirm
-- on the card in a signed-in session (ADR 0007); the row is single-use and bound
-- to the SHA-256 of the exact stored payload. Kinds, agents and origins are Go
-- lists, not CHECKs, so later tickets (calendar writes, Zoho sends) add values
-- without a migration. 'expired' is not a status: expiry is worked out on read
-- from expires_at, so asking never writes. idem_key and the 'applying' and
-- 'failed' statuses are the hook for a later ticket that applies outside one
-- transaction; this ticket applies inside it.
-- Instants are written by the app (clock.FormatInstant): no SQL default.
-- Rollback: DROP TABLE approval_requests; then remove this file's row from
-- schema_migrations. Nothing else references the table; an older binary ignores it.
CREATE TABLE approval_requests (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    agent TEXT NOT NULL CHECK (length(agent) BETWEEN 1 AND 40),
    kind TEXT NOT NULL CHECK (length(kind) BETWEEN 1 AND 60),
    origin TEXT NOT NULL CHECK (length(origin) BETWEEN 1 AND 40),
    question_id INTEGER REFERENCES assistant_turns(id) ON DELETE CASCADE,
    payload TEXT NOT NULL CHECK (length(payload) BETWEEN 2 AND 4096),
    payload_hash TEXT NOT NULL CHECK (length(payload_hash) = 64),
    idem_key TEXT NOT NULL UNIQUE CHECK (length(idem_key) = 64),
    tainted INTEGER NOT NULL DEFAULT 1 CHECK (tainted IN (0, 1)),
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'applying', 'applied', 'failed', 'dismissed', 'refused')),
    target_ref TEXT CHECK (target_ref IS NULL OR length(target_ref) <= 200),
    created_at TEXT NOT NULL CHECK (length(created_at) = 30),
    expires_at TEXT NOT NULL CHECK (length(expires_at) = 30),
    decided_at TEXT CHECK (decided_at IS NULL OR length(decided_at) = 30)
);
CREATE INDEX approval_requests_status ON approval_requests(status, expires_at);
CREATE INDEX approval_requests_question ON approval_requests(question_id);
