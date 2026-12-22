-- GYST-308: the Secretary's stored mail count, one row per mail account. Lives in
-- data/sync.db (ADR 0002), never in lifeops.db, and is not backed up: a restore
-- means a re-sync. Provider-neutral: Zoho now, Gmail (GYST-271) writes the same
-- table under its own integration name, so a later ticket may not reuse this
-- timestamp.
--
-- Q1 of GYST-308 is not yet answered by Jay; built to option A, count only: no sender, subject, snippet,
-- address or id is kept, so this file creates no per-message table. A ticket that
-- is later allowed to store headers adds one in a file that sorts after this.
CREATE TABLE mail_sync (
    integration  TEXT NOT NULL,
    account_ref  TEXT NOT NULL,
    synced_at    TEXT NOT NULL,
    -- Unread messages in the Inbox, counted up to 1000.
    unread_count INTEGER NOT NULL CHECK (unread_count >= 0 AND unread_count <= 1000),
    -- 1 when the Inbox holds more unread than the count: shown as "1000+".
    unread_more  INTEGER NOT NULL CHECK (unread_more IN (0, 1)),
    PRIMARY KEY (integration, account_ref)
) WITHOUT ROWID;
