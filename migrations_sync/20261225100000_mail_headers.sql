-- GYST-323: mail headers under the owner's standing authorization (ADR 0017
-- section 9). Lives in data/sync.db (ADR 0002), never in lifeops.db, and is not
-- backed up: a restore means a re-sync. Provider-neutral: Zoho now, Gmail
-- (GYST-271) writes the same table under its own integration name.
--
-- The columns ARE the policy: sender, subject, received time and read state of
-- the latest Inbox messages, plus the keys the schema needs. There is no body,
-- snippet, recipient, attachment or provider message id column, and a test pins
-- the exact column list. The header field list is pending the owner's
-- confirmation (GYST-323): change it only in a new numbered file.
--
-- Rollback: both tables hold only derived copies, so the down path is
-- DROP TABLE mail_headers; DROP TABLE mail_ai_switch; and removing the two
-- schema_migrations row names. A sync re-creates the rows; the switch reads Off
-- until Jay turns it on again.
CREATE TABLE mail_headers (
    integration TEXT NOT NULL,
    account_ref TEXT NOT NULL,
    -- 1 is the newest message; at most 50 rows per account.
    position    INTEGER NOT NULL CHECK (position >= 1 AND position <= 50),
    received_at TEXT NOT NULL,
    sender      TEXT NOT NULL,
    subject     TEXT NOT NULL,
    unread      INTEGER NOT NULL CHECK (unread IN (0, 1)),
    PRIMARY KEY (integration, account_ref, position)
) WITHOUT ROWID;

-- One row, id 1. A missing row reads Off (fail closed), so a sync.db reset turns
-- mail off; only an explicit On from Settings or a first connect writes On.
CREATE TABLE mail_ai_switch (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    on_flag    INTEGER NOT NULL CHECK (on_flag IN (0, 1)),
    changed_at TEXT NOT NULL
);
