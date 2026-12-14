-- AI spending ledger (GYST-199, Issue #348, PR A1). Additive only.
-- One row per AI call. A row is inserted as 'reserved' before the request is
-- sent, with its worst-case cost in reserved_micro (micro-USD, 1 USD = 1000000),
-- then settled to one of the other states. Spend is counted from this table
-- only; nothing else holds money state.
-- Rollback: deploy the older binary and leave the table and this file's
-- schema_migrations row in place. An older binary ignores the table.
--
-- Instants are written by the app through clock.FormatInstant: no SQL default.
CREATE TABLE ai_spend_ledger (
    id INTEGER PRIMARY KEY,
    agent TEXT NOT NULL CHECK (length(agent) BETWEEN 1 AND 40),
    task TEXT NOT NULL CHECK (length(task) BETWEEN 1 AND 40),
    provider TEXT NOT NULL CHECK (provider IN ('anthropic', 'openai')),
    model TEXT NOT NULL CHECK (length(model) BETWEEN 1 AND 64),
    class TEXT NOT NULL CHECK (class IN ('normal', 'urgent')),
    state TEXT NOT NULL CHECK (state IN ('reserved', 'settled', 'released', 'unclear', 'expired')),
    reserved_micro INTEGER NOT NULL CHECK (reserved_micro >= 0),
    -- The day the prices were read and the table's revision, so a figure can be
    -- traced to the prices it used. Written at reservation, never changed.
    price_date TEXT NOT NULL CHECK (length(price_date) = 10 AND price_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    price_rev INTEGER NOT NULL CHECK (price_rev >= 1),
    settled_micro INTEGER CHECK (settled_micro IS NULL OR settled_micro >= 0),
    corrected_micro INTEGER CHECK (corrected_micro IS NULL OR corrected_micro >= 0),
    input_tokens INTEGER NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens INTEGER NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    created_at TEXT NOT NULL CHECK (length(created_at) = 30),
    settled_at TEXT CHECK (settled_at IS NULL OR length(settled_at) = 30)
);

CREATE INDEX ai_spend_ledger_created ON ai_spend_ledger (created_at);
CREATE INDEX ai_spend_ledger_state ON ai_spend_ledger (state);
