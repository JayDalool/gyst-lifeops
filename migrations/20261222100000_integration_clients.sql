-- GYST-290 (child B of GYST-277): OAuth client secrets and the non-secret
-- connection facts of the Google and Zoho integrations. Additive only: two new
-- tables, their triggers, and three triggers on old tables. No column or
-- trigger of an old table is changed or dropped, and no merged migration is
-- edited (AGENTS.md rule 7, RULES.md 2.5).
--
-- integration_client_secrets holds the OAuth client secret of a grant, one
-- active row per <grant>_client gate. It is a sibling of integration_credentials
-- because that table's kind CHECK can't be widened without a rebuild. Every
-- trigger below copies its credential_* twin and is NULL-safe (IS / IS NOT).
-- A uid or key_id may live in only one of the two tables, so the sweep that
-- deletes a revoked row's key file can never delete a live row's key.
--
-- integration_connections holds non-secret facts, keyed by (integration,
-- account_ref). account_ref '' is the grant row (client_id, api_base); a
-- 32-hex account_ref is one connected account, named by account_label
-- ("main", "second"). No row exists until a later ticket writes one, so there
-- is nothing to backfill. No secret column.
--
-- Rollback, only while integration_client_secrets holds no row. Run in this
-- order (the triggers on the old tables first, or every gate update and
-- credential insert would fail on a missing table), then drilled by
-- internal/db/integration_clients_migrate_test.go:
--   DROP TRIGGER client_secret_gate_revoke;
--   DROP TRIGGER credential_client_guard_insert;
--   DROP TRIGGER credential_client_guard_key;
--   DROP TABLE integration_client_secrets;
--   DROP TABLE integration_connections;
--   DELETE FROM schema_migrations WHERE filename = '20261222100000_integration_clients.sql';
-- After a client secret was saved: deploy the older binary and leave every
-- table, trigger, row and key file in place (an older binary ignores them).
-- Never delete rows, gates or key files for a rollback (docs/runbooks/restore.md).

CREATE TABLE integration_client_secrets (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    uid TEXT NOT NULL UNIQUE CHECK (typeof(uid) = 'text' AND length(uid) = 32 AND uid NOT GLOB '*[^0-9a-f]*'),
    integration TEXT NOT NULL REFERENCES integration_gates(integration) CHECK (typeof(integration) = 'text' AND integration GLOB '*_client'),
    scope_profile TEXT NOT NULL CHECK (typeof(scope_profile) = 'text'
        AND length(scope_profile) BETWEEN 2 AND 48 AND scope_profile NOT GLOB '*[^a-z0-9_.]*'),
    epoch INTEGER NOT NULL CHECK (typeof(epoch) = 'integer' AND epoch >= 1),
    generation INTEGER NOT NULL CHECK (typeof(generation) = 'integer' AND generation >= 1),
    key_id TEXT NOT NULL UNIQUE CHECK (typeof(key_id) = 'text' AND length(key_id) = 32 AND key_id NOT GLOB '*[^0-9a-f]*'),
    ciphertext BLOB CHECK (ciphertext IS NULL OR (typeof(ciphertext) = 'blob' AND length(ciphertext) BETWEEN 17 AND 8208)),
    nonce BLOB CHECK (nonce IS NULL OR (typeof(nonce) = 'blob' AND length(nonce) = 12)),
    state TEXT NOT NULL CHECK (typeof(state) = 'text' AND state IN ('active', 'revoked')),
    created_at TEXT NOT NULL CHECK (typeof(created_at) = 'text' AND length(created_at) = 30
        AND created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', created_at) IS substr(created_at, 1, 19)),
    last_used_at TEXT CHECK ((last_used_at IS NULL OR (typeof(last_used_at) = 'text' AND length(last_used_at) = 30
        AND last_used_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', last_used_at) IS substr(last_used_at, 1, 19)))),
    revoked_at TEXT CHECK ((revoked_at IS NULL OR (typeof(revoked_at) = 'text' AND length(revoked_at) = 30
        AND revoked_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', revoked_at) IS substr(revoked_at, 1, 19)))),
    CHECK ((state = 'active' AND ciphertext IS NOT NULL AND nonce IS NOT NULL AND revoked_at IS NULL)
        OR (state = 'revoked' AND ciphertext IS NULL AND nonce IS NULL AND revoked_at IS NOT NULL))
);

CREATE UNIQUE INDEX idx_client_secret_live ON integration_client_secrets(integration) WHERE state = 'active';

CREATE TRIGGER client_secret_insert BEFORE INSERT ON integration_client_secrets
WHEN NEW.state IS NOT 'active' OR NEW.generation IS NOT 1 OR NEW.last_used_at IS NOT NULL
  OR NOT EXISTS (SELECT 1 FROM integration_gates g WHERE g.integration IS NEW.integration AND g.state = 'on' AND g.epoch IS NEW.epoch)
  OR EXISTS (SELECT 1 FROM integration_client_secrets c
              WHERE c.id IS NEW.id OR c.uid IS NEW.uid OR c.key_id IS NEW.key_id
                 OR (c.state = 'active' AND c.integration IS NEW.integration))
  OR EXISTS (SELECT 1 FROM integration_credentials c WHERE c.uid IS NEW.uid OR c.key_id IS NEW.key_id)
BEGIN SELECT RAISE(ABORT, 'client secret insert'); END;

CREATE TRIGGER client_secret_rowid AFTER INSERT ON integration_client_secrets
WHEN NEW.id <= 0 OR NEW.rowid <= 0
BEGIN SELECT RAISE(ABORT, 'client secret rowid'); END;

CREATE TRIGGER client_secret_identity BEFORE UPDATE ON integration_client_secrets
WHEN NEW.id IS NOT OLD.id OR NEW.uid IS NOT OLD.uid OR NEW.integration IS NOT OLD.integration
  OR NEW.scope_profile IS NOT OLD.scope_profile OR NEW.epoch IS NOT OLD.epoch OR NEW.created_at IS NOT OLD.created_at
  OR (NEW.state = 'revoked' AND (NEW.key_id IS NOT OLD.key_id OR NEW.generation IS NOT OLD.generation))
BEGIN SELECT RAISE(ABORT, 'client secret identity'); END;

CREATE TRIGGER client_secret_final BEFORE UPDATE ON integration_client_secrets
WHEN OLD.state = 'revoked'
BEGIN SELECT RAISE(ABORT, 'client secret final'); END;

CREATE TRIGGER client_secret_generation BEFORE UPDATE ON integration_client_secrets
WHEN NEW.state = 'active' AND (
     (NEW.generation IS OLD.generation AND (NEW.ciphertext IS NOT OLD.ciphertext OR NEW.nonce IS NOT OLD.nonce OR NEW.key_id IS NOT OLD.key_id))
  OR (NEW.generation IS NOT OLD.generation AND (NEW.generation IS NOT OLD.generation + 1 OR NEW.ciphertext IS OLD.ciphertext OR NEW.nonce IS OLD.nonce
      OR NOT EXISTS (SELECT 1 FROM integration_gates g WHERE g.integration IS NEW.integration AND g.state = 'on' AND g.epoch IS NEW.epoch)))
  OR (NEW.key_id IS NOT OLD.key_id AND (EXISTS (SELECT 1 FROM integration_client_secrets c WHERE c.key_id IS NEW.key_id)
      OR EXISTS (SELECT 1 FROM integration_credentials c WHERE c.key_id IS NEW.key_id))))
BEGIN SELECT RAISE(ABORT, 'client secret generation'); END;

CREATE TRIGGER client_secret_delete BEFORE DELETE ON integration_client_secrets
BEGIN SELECT RAISE(ABORT, 'client secret delete'); END;

-- Revoking a <grant>_client gate clears its secret in the same statement.
-- Revoking the grant gate does not touch it: the two gates are independent.
CREATE TRIGGER client_secret_gate_revoke AFTER UPDATE ON integration_gates
WHEN NEW.state = 'revoked'
BEGIN
    UPDATE integration_client_secrets SET state = 'revoked', ciphertext = NULL, nonce = NULL, revoked_at = NEW.changed_at
     WHERE integration = NEW.integration AND state = 'active';
END;

-- The two tables may never share a uid or key_id, and a *_client name may not
-- be a credential row: a routing slip in the app then fails loudly here.
CREATE TRIGGER credential_client_guard_insert BEFORE INSERT ON integration_credentials
WHEN NEW.integration GLOB '*_client'
  OR EXISTS (SELECT 1 FROM integration_client_secrets c WHERE c.uid IS NEW.uid OR c.key_id IS NEW.key_id)
BEGIN SELECT RAISE(ABORT, 'credential client guard'); END;

CREATE TRIGGER credential_client_guard_key BEFORE UPDATE OF key_id ON integration_credentials
WHEN EXISTS (SELECT 1 FROM integration_client_secrets c WHERE c.key_id IS NEW.key_id)
BEGIN SELECT RAISE(ABORT, 'credential client guard key'); END;

CREATE TABLE integration_connections (
    integration TEXT NOT NULL REFERENCES integration_gates(integration)
        CHECK (typeof(integration) = 'text' AND integration NOT GLOB '*_client'),
    account_ref TEXT NOT NULL CHECK (typeof(account_ref) = 'text'
        AND (account_ref = '' OR (length(account_ref) = 32 AND account_ref NOT GLOB '*[^0-9a-f]*'))),
    account_label TEXT CHECK (account_label IS NULL OR (typeof(account_label) = 'text'
        AND length(account_label) BETWEEN 2 AND 12 AND account_label NOT GLOB '*[^a-z]*')),
    client_id TEXT CHECK (client_id IS NULL OR (typeof(client_id) = 'text'
        AND length(client_id) BETWEEN 1 AND 200 AND client_id NOT GLOB '*[^A-Za-z0-9._-]*')),
    display_label TEXT CHECK (display_label IS NULL OR (typeof(display_label) = 'text' AND length(display_label) BETWEEN 1 AND 254)),
    external_ref TEXT CHECK (external_ref IS NULL OR (typeof(external_ref) = 'text' AND length(external_ref) BETWEEN 1 AND 200)),
    api_base TEXT CHECK (api_base IS NULL OR (typeof(api_base) = 'text' AND length(api_base) BETWEEN 9 AND 200 AND api_base GLOB 'https://*')),
    read_enabled INTEGER NOT NULL DEFAULT 0 CHECK (typeof(read_enabled) = 'integer' AND read_enabled IN (0, 1)),
    write_mode TEXT NOT NULL DEFAULT 'off' CHECK (typeof(write_mode) = 'text' AND write_mode IN ('off', 'ask')),
    last_test_at TEXT CHECK ((last_test_at IS NULL OR (typeof(last_test_at) = 'text' AND length(last_test_at) = 30
        AND last_test_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', last_test_at) IS substr(last_test_at, 1, 19)))),
    last_test_outcome TEXT CHECK (last_test_outcome IS NULL OR (typeof(last_test_outcome) = 'text'
        AND last_test_outcome IN ('ok', 'reconnect', 'scope_missing', 'unreachable'))),
    last_sync_at TEXT CHECK ((last_sync_at IS NULL OR (typeof(last_sync_at) = 'text' AND length(last_sync_at) = 30
        AND last_sync_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', last_sync_at) IS substr(last_sync_at, 1, 19)))),
    last_error_code TEXT CHECK (last_error_code IS NULL OR (typeof(last_error_code) = 'text'
        AND length(last_error_code) BETWEEN 2 AND 32 AND last_error_code NOT GLOB '*[^a-z_]*')),
    updated_at TEXT NOT NULL CHECK (typeof(updated_at) = 'text' AND length(updated_at) = 30
        AND updated_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', updated_at) IS substr(updated_at, 1, 19)),
    PRIMARY KEY (integration, account_ref),
    -- The label is what an account row has and the grant row lacks. NOT NULL on
    -- an account row is this CHECK (a NULL label makes the comparison false).
    CHECK ((account_ref = '') = (account_label IS NULL)),
    -- Grant fields live only on the grant row ...
    CHECK (account_ref = '' OR (client_id IS NULL AND api_base IS NULL)),
    -- ... and account fields only on an account row. The read and write switches
    -- are per account, so the grant row keeps their defaults.
    CHECK (account_ref <> '' OR (display_label IS NULL AND external_ref IS NULL AND last_test_at IS NULL
        AND last_test_outcome IS NULL AND last_sync_at IS NULL AND last_error_code IS NULL
        AND read_enabled = 0 AND write_mode = 'off'))
);

CREATE UNIQUE INDEX idx_connection_label ON integration_connections(integration, account_label) WHERE account_ref <> '';
