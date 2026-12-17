-- Secretary chat memory (GYST-256, Issue #349). Additive only.
-- One row per typed question ('user') and per saved reply ('assistant'). A reply
-- names its question; a question with no reply is a turn that crashed or was
-- stopped, and the page says so. Replies cascade with their question.
-- AUTOINCREMENT: a question id is never reused after Clear or the 365-day prune,
-- so a late reply from before a Clear can never attach to a newer question.
-- Instants are written by the app (clock.FormatInstant): no SQL default.
-- Rollback: DROP TABLE assistant_turns; then remove this file's row from
-- schema_migrations. Nothing else references the table; an older binary ignores it.
CREATE TABLE assistant_turns (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    role TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    text TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 8000),
    question_id INTEGER REFERENCES assistant_turns(id) ON DELETE CASCADE,
    -- 'answer' is the model's reply; 'notice' is one of the server's fixed sentences
    -- (guard hit, stopped turn). Questions are always 'answer'.
    kind TEXT NOT NULL DEFAULT 'answer' CHECK (kind IN ('answer', 'notice')),
    -- Comma-separated tool names the reply read (the "Looked at" line); no values.
    looked_at TEXT NOT NULL DEFAULT '' CHECK (length(looked_at) <= 400),
    -- How many items the turn left out (guard hits in list rows); 0 for a question.
    left_out INTEGER NOT NULL DEFAULT 0 CHECK (left_out >= 0),
    created_at TEXT NOT NULL CHECK (length(created_at) = 30),
    CHECK ((role = 'user' AND question_id IS NULL) OR (role = 'assistant' AND question_id IS NOT NULL))
);
CREATE INDEX assistant_turns_question ON assistant_turns(question_id);
CREATE INDEX assistant_turns_created ON assistant_turns(created_at);
