-- GYST-270: the Secretary's stored copy of Google primary-calendar events.
-- Lives in data/sync.db (ADR 0002), never in lifeops.db, and is not backed up:
-- a restore means a re-sync. Times are UTC instants written by the app through
-- clock.FormatInstant (fixed width, so TEXT order is time order). Only the
-- fields the brief needs are kept: no description, location, attendee,
-- organizer, creator, link or calendar id.
CREATE TABLE calendar_events (
    integration TEXT NOT NULL,
    account_ref TEXT NOT NULL,
    event_id    TEXT NOT NULL,
    starts_at   TEXT NOT NULL,
    ends_at     TEXT NOT NULL,
    all_day     INTEGER NOT NULL CHECK (all_day IN (0, 1)),
    busy        INTEGER NOT NULL CHECK (busy IN (0, 1)),
    title       TEXT NOT NULL CHECK (length(CAST(title AS BLOB)) <= 1024),
    PRIMARY KEY (integration, account_ref, event_id)
) WITHOUT ROWID;

CREATE INDEX calendar_events_by_start ON calendar_events (integration, account_ref, starts_at);

-- One synced-at per account, written in the same transaction as its events.
CREATE TABLE calendar_sync (
    integration TEXT NOT NULL,
    account_ref TEXT NOT NULL,
    synced_at   TEXT NOT NULL,
    PRIMARY KEY (integration, account_ref)
) WITHOUT ROWID;
