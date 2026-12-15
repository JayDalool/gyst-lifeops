-- AI spending ledger (GYST-199, Issue #348, PR A1). Additive only.
-- One row per AI call. A row is inserted as 'reserved' before the request is
-- sent, with its worst-case cost in reserved_micro (micro-USD, 1 USD = 1000000),
-- then settled to one of the other states. Spend is counted from this table and
-- ai_spend_corrections only; nothing else holds money state.
-- Rollback: deploy the older binary and leave the table and this file's
-- schema_migrations row in place. An older binary ignores the table.
--
-- Instants are written by the app through clock.FormatInstant: no SQL default.
CREATE TABLE ai_spend_ledger (
    -- id > 0: a row with id -1 would sort below every insert and block them.
    id INTEGER PRIMARY KEY CHECK (id > 0),
    agent TEXT NOT NULL CHECK (length(agent) BETWEEN 1 AND 40),
    task TEXT NOT NULL CHECK (length(task) BETWEEN 1 AND 40),
    provider TEXT NOT NULL CHECK (provider IN ('anthropic', 'openai')),
    model TEXT NOT NULL CHECK (length(model) BETWEEN 1 AND 64),
    class TEXT NOT NULL CHECK (class IN ('normal', 'urgent')),
    state TEXT NOT NULL CHECK (state IN ('reserved', 'settled', 'released', 'unclear', 'expired', 'held')),
    -- A reservation is a positive whole number of micro-USD, capped far below
    -- anything real (100000 USD) so sums cannot overflow (GYST-199 review).
    reserved_micro INTEGER NOT NULL CHECK (typeof(reserved_micro) = 'integer' AND reserved_micro BETWEEN 1 AND 100000000000),
    -- The day the prices were read and the table's revision, so a figure can be
    -- traced to the prices it used. Written at reservation, never changed.
    price_date TEXT NOT NULL CHECK (length(price_date) = 10 AND price_date GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]'),
    price_rev INTEGER NOT NULL CHECK (price_rev >= 1),
    settled_micro INTEGER CHECK (settled_micro IS NULL
        OR (typeof(settled_micro) = 'integer' AND settled_micro BETWEEN 0 AND 100000000000)),
    -- NULL when the reply gave no usable usage (unclear, released): 0 would
    -- read as "nothing was used".
    input_tokens INTEGER CHECK (input_tokens IS NULL OR (typeof(input_tokens) = 'integer' AND input_tokens >= 0)),
    output_tokens INTEGER CHECK (output_tokens IS NULL OR (typeof(output_tokens) = 'integer' AND output_tokens >= 0)),
    -- Cache counts and the model that answered, from the reply; NULL when the
    -- reply did not report them. They are part of input_tokens, not extra.
    cache_creation_tokens INTEGER CHECK (cache_creation_tokens IS NULL OR (typeof(cache_creation_tokens) = 'integer' AND cache_creation_tokens >= 0)),
    cache_read_tokens INTEGER CHECK (cache_read_tokens IS NULL OR (typeof(cache_read_tokens) = 'integer' AND cache_read_tokens >= 0)),
    served_model TEXT CHECK (served_model IS NULL OR length(served_model) BETWEEN 1 AND 64),
    created_at TEXT NOT NULL CHECK (length(created_at) = 30),
    settled_at TEXT CHECK (settled_at IS NULL OR length(settled_at) = 30),
    -- The application-timezone month (YYYY-MM) of the one clock reading taken
    -- at reservation. Fixed on the row: a zone change, DST or a settlement
    -- after midnight never moves it. Counted spend is every row whose month is
    -- the current month or later, so a clock set back cannot free money.
    app_month TEXT NOT NULL CHECK (length(app_month) = 7 AND app_month GLOB '[0-9][0-9][0-9][0-9]-[01][0-9]'),
    -- Set once by the app when a run row's stamp lies ahead of the clock (the
    -- clock was set back): the instant the pause is counted from instead.
    -- It is the only column that may change on a final row.
    effective_at TEXT CHECK (effective_at IS NULL OR length(effective_at) = 30),
    -- State, time and amount agree. A settled row always has its cost (a NULL
    -- cost would be skipped by SUM and read as free), its tokens and the model
    -- that answered; a release is exactly 0; every other open or unclear state
    -- has no settled cost, so its worst case keeps counting.
    CHECK (
        (state = 'reserved' AND settled_micro IS NULL AND settled_at IS NULL AND input_tokens IS NULL AND output_tokens IS NULL AND served_model IS NULL)
     OR (state = 'expired' AND settled_micro IS NULL)
     OR (state = 'settled' AND settled_micro IS NOT NULL AND settled_at IS NOT NULL
         AND input_tokens IS NOT NULL AND output_tokens IS NOT NULL AND served_model IS NOT NULL)
     OR (state = 'released' AND settled_micro IS NOT NULL AND settled_micro = 0 AND settled_at IS NOT NULL AND input_tokens IS NULL AND output_tokens IS NULL)
     OR (state IN ('unclear', 'held') AND settled_micro IS NULL AND settled_at IS NOT NULL)
    )
);

CREATE INDEX ai_spend_ledger_created ON ai_spend_ledger (created_at);
CREATE INDEX ai_spend_ledger_month ON ai_spend_ledger (app_month);
CREATE INDEX ai_spend_ledger_state ON ai_spend_ledger (state);

-- Append-only (plan P3). A row starts as a reservation, and INSERT OR REPLACE
-- cannot replace one (a REPLACE fires the insert trigger, not the delete one).
CREATE TRIGGER ai_spend_ledger_insert BEFORE INSERT ON ai_spend_ledger
WHEN NEW.state <> 'reserved' OR NEW.settled_micro IS NOT NULL
  OR EXISTS (SELECT 1 FROM ai_spend_ledger WHERE id = NEW.id)
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger rows start reserved and are never replaced'); END;

-- A settled, released, unclear or held row is final ('held' is a dated served
-- model name whose billing is not verified: worst case, outside the breaker);
-- so is any row that has a correction. A correction never changes a ledger row:
-- it is its own row below.
CREATE TRIGGER ai_spend_ledger_final BEFORE UPDATE ON ai_spend_ledger
WHEN (OLD.state IN ('settled', 'released', 'unclear', 'held')
  OR EXISTS (SELECT 1 FROM ai_spend_corrections WHERE ledger_id = OLD.id))
  AND NOT (OLD.effective_at IS NULL AND NEW.effective_at IS NOT NULL
    AND NEW.state IS OLD.state AND NEW.settled_micro IS OLD.settled_micro AND NEW.settled_at IS OLD.settled_at
    AND NEW.input_tokens IS OLD.input_tokens AND NEW.output_tokens IS OLD.output_tokens
    AND NEW.cache_creation_tokens IS OLD.cache_creation_tokens AND NEW.cache_read_tokens IS OLD.cache_read_tokens
    AND NEW.served_model IS OLD.served_model)
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger row is final'); END;

CREATE TRIGGER ai_spend_ledger_no_reopen BEFORE UPDATE ON ai_spend_ledger
WHEN OLD.state = 'expired' AND NEW.state = 'reserved'
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger reservation cannot reopen'); END;

-- A row is released only from 'reserved': an expired row (its settle was late or
-- lost) may become settled, unclear or held, never released.
CREATE TRIGGER ai_spend_ledger_release_from_reserved BEFORE UPDATE ON ai_spend_ledger
WHEN NEW.state = 'released' AND OLD.state <> 'reserved'
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger only a reserved row can be released'); END;

CREATE TRIGGER ai_spend_ledger_identity BEFORE UPDATE ON ai_spend_ledger
WHEN NEW.id IS NOT OLD.id OR NEW.agent IS NOT OLD.agent OR NEW.task IS NOT OLD.task
  OR NEW.provider IS NOT OLD.provider OR NEW.model IS NOT OLD.model OR NEW.class IS NOT OLD.class
  OR NEW.reserved_micro IS NOT OLD.reserved_micro OR NEW.price_date IS NOT OLD.price_date
  OR NEW.price_rev IS NOT OLD.price_rev OR NEW.created_at IS NOT OLD.created_at OR NEW.app_month IS NOT OLD.app_month
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger reservation is fixed'); END;

CREATE TRIGGER ai_spend_ledger_no_delete BEFORE DELETE ON ai_spend_ledger
BEGIN SELECT RAISE(ABORT, 'ai_spend_ledger is append-only'); END;

-- Jay's correction of a held amount (GYST-199, plan P3): one append-only row per
-- ledger row, written with its audit record in one transaction. It never changes
-- or deletes a ledger row; counted spend reads the ledger and these rows.
CREATE TABLE ai_spend_corrections (
    id INTEGER PRIMARY KEY CHECK (id > 0),
    ledger_id INTEGER NOT NULL UNIQUE REFERENCES ai_spend_ledger(id),
    corrected_micro INTEGER NOT NULL CHECK (typeof(corrected_micro) = 'integer' AND corrected_micro >= 0),
    reason TEXT NOT NULL CHECK (reason IN ('console_not_billed', 'console_billed_less')),
    corrected_at TEXT NOT NULL CHECK (length(corrected_at) = 30)
);

-- Only a held row (unclear, expired or held), only downwards (never above what was
-- held), once. A settled, released or reserved row cannot be corrected. "The
-- Console billed nothing" means exactly 0.
CREATE TRIGGER ai_spend_corrections_insert BEFORE INSERT ON ai_spend_corrections
WHEN (NEW.reason = 'console_not_billed' AND NEW.corrected_micro <> 0)
  OR EXISTS (SELECT 1 FROM ai_spend_corrections WHERE id = NEW.id OR ledger_id = NEW.ledger_id)
  OR NOT EXISTS (SELECT 1 FROM ai_spend_ledger WHERE id = NEW.ledger_id
                 AND state IN ('unclear', 'expired', 'held') AND NEW.corrected_micro <= reserved_micro)
BEGIN SELECT RAISE(ABORT, 'correction refused'); END;
CREATE TRIGGER ai_spend_corrections_no_update BEFORE UPDATE ON ai_spend_corrections
BEGIN SELECT RAISE(ABORT, 'ai_spend_corrections is append-only'); END;
CREATE TRIGGER ai_spend_corrections_no_delete BEFORE DELETE ON ai_spend_corrections
BEGIN SELECT RAISE(ABORT, 'ai_spend_corrections is append-only'); END;
