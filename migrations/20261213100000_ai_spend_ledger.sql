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

-- Append-only (plan P3). A row starts as a reservation and INSERT OR REPLACE
-- cannot replace one (a REPLACE fires the insert trigger, not the delete one).
CREATE TRIGGER ai_spend_ledger_insert BEFORE INSERT ON ai_spend_ledger
WHEN NEW.state <> 'reserved' OR NEW.settled_micro IS NOT NULL OR NEW.corrected_micro IS NOT NULL
  OR EXISTS (SELECT 1 FROM ai_spend_ledger WHERE id = NEW.id)
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger rows start reserved and are never replaced'); END;

-- A settled or released row is final; so is any row that has a correction.
CREATE TRIGGER ai_spend_ledger_final BEFORE UPDATE ON ai_spend_ledger
WHEN OLD.state IN ('settled', 'released') OR OLD.corrected_micro IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger row is final'); END;

-- An unclear row keeps its figures; only a correction may be added to it.
CREATE TRIGGER ai_spend_ledger_unclear_fixed BEFORE UPDATE ON ai_spend_ledger
WHEN OLD.state = 'unclear' AND (NEW.state IS NOT 'unclear' OR NEW.settled_micro IS NOT OLD.settled_micro
  OR NEW.input_tokens IS NOT OLD.input_tokens OR NEW.output_tokens IS NOT OLD.output_tokens
  OR NEW.settled_at IS NOT OLD.settled_at)
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger unclear row only takes a correction'); END;

CREATE TRIGGER ai_spend_ledger_no_reopen BEFORE UPDATE ON ai_spend_ledger
WHEN OLD.state = 'expired' AND NEW.state = 'reserved'
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger reservation cannot reopen'); END;

CREATE TRIGGER ai_spend_ledger_identity BEFORE UPDATE ON ai_spend_ledger
WHEN NEW.id IS NOT OLD.id OR NEW.agent IS NOT OLD.agent OR NEW.task IS NOT OLD.task
  OR NEW.provider IS NOT OLD.provider OR NEW.model IS NOT OLD.model OR NEW.class IS NOT OLD.class
  OR NEW.reserved_micro IS NOT OLD.reserved_micro OR NEW.price_date IS NOT OLD.price_date
  OR NEW.price_rev IS NOT OLD.price_rev OR NEW.created_at IS NOT OLD.created_at
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger reservation is fixed'); END;

-- A correction only lowers a held amount: an unclear or expired row, to no more
-- than was held, with nothing else on the row changing.
CREATE TRIGGER ai_spend_ledger_correction BEFORE UPDATE ON ai_spend_ledger
WHEN NEW.corrected_micro IS NOT NULL AND (OLD.state NOT IN ('unclear', 'expired')
  OR NEW.corrected_micro > OLD.reserved_micro OR NEW.state IS NOT OLD.state
  OR NEW.settled_micro IS NOT OLD.settled_micro OR NEW.settled_at IS NOT OLD.settled_at
  OR NEW.input_tokens IS NOT OLD.input_tokens OR NEW.output_tokens IS NOT OLD.output_tokens)
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger correction refused'); END;

CREATE TRIGGER ai_spend_ledger_no_delete BEFORE DELETE ON ai_spend_ledger
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger is append-only'); END;
