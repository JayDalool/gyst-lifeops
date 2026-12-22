-- Send hold and attempt stamp for approvals that leave the process (GYST-322,
-- ADR 0017 section 8). Additive only.
-- send_after: the instant a confirmed send may first be tried (Confirm + 20 s);
--   Cancel works until then. attempt_at: the instant the one provider attempt was
--   stamped; set once by a guarded UPDATE, never cleared, so a row that has it is
--   never sent again. Both are canonical instants written by the app.
-- mail_send_addresses: the "5 new addresses a day" cap. addr_mac is a keyed
--   HMAC-SHA-256 (hex) of the lower-cased address, never the address itself; the
--   key lives in a 0600 file beside the database, not in the environment.
-- Rollback: an older binary ignores both columns and the table. To undo:
--   DROP TABLE mail_send_addresses; ALTER TABLE approval_requests DROP COLUMN send_after;
--   ALTER TABLE approval_requests DROP COLUMN attempt_at;
--   then delete this file's row from schema_migrations.
ALTER TABLE approval_requests ADD COLUMN send_after TEXT CHECK (send_after IS NULL OR length(send_after) = 30);
ALTER TABLE approval_requests ADD COLUMN attempt_at TEXT CHECK (attempt_at IS NULL OR length(attempt_at) = 30);

CREATE TABLE mail_send_addresses (
    addr_mac TEXT PRIMARY KEY CHECK (length(addr_mac) = 64),
    first_sent_at TEXT NOT NULL CHECK (length(first_sent_at) = 30)
);
CREATE INDEX mail_send_addresses_first ON mail_send_addresses(first_sent_at);
