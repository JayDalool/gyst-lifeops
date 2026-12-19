-- GYST-201 K1: encrypted integration credential store. Additive only: two new
-- tables and their triggers, no column of an old table touched.
-- Instants are written by the app with clock.FormatInstant. No SQL clock, no
-- WITHOUT ROWID, no plaintext column. The key of a row is NOT in the database:
-- it is one file per credential in data/credentials, named after the
-- integration and the key_id.
-- Rollback: deploy the older binary and leave both tables, data/credentials and
-- the schema_migrations row in place (an older binary ignores both tables).
-- Never delete rows, markers or key files for a rollback (docs/runbooks/restore.md).

CREATE TABLE integration_gates (
    integration TEXT NOT NULL PRIMARY KEY CHECK (typeof(integration) = 'text'
        AND length(integration) BETWEEN 2 AND 32 AND integration NOT GLOB '*[^a-z_]*'),
    state TEXT NOT NULL CHECK (typeof(state) = 'text' AND state IN ('on', 'revoked')),
    epoch INTEGER NOT NULL CHECK (typeof(epoch) = 'integer' AND epoch >= 1),
    changed_at TEXT NOT NULL CHECK (typeof(changed_at) = 'text' AND length(changed_at) = 30
        AND changed_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', changed_at) IS substr(changed_at, 1, 19))
);

-- kind: only what 19A "Secrets layout" and ADR 0002 already allow in the
-- database, plus oauth_client (the OAuth client secret of an integration, kept in
-- the vault at Jay's request via the lead, ADR 0017; the accepted plan listed
-- it as environment-only, so this is a recorded deviation). An app password or a server token (Hevy, GitHub, Jira, Slack,
-- VAPID, telephone, OAuth client secret) has no kind, so it can't be a row.
CREATE TABLE integration_credentials (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    uid TEXT NOT NULL UNIQUE CHECK (typeof(uid) = 'text' AND length(uid) = 32 AND uid NOT GLOB '*[^0-9a-f]*'),
    integration TEXT NOT NULL REFERENCES integration_gates(integration) CHECK (typeof(integration) = 'text'),
    kind TEXT NOT NULL CHECK (typeof(kind) = 'text' AND kind IN ('oauth_refresh', 'oauth_client', 'ai_key')),
    account_ref TEXT NOT NULL CHECK (typeof(account_ref) = 'text'
        AND (account_ref = '' OR (length(account_ref) = 32 AND account_ref NOT GLOB '*[^0-9a-f]*'))),
    scope_profile TEXT NOT NULL CHECK (typeof(scope_profile) = 'text'
        AND length(scope_profile) BETWEEN 2 AND 48 AND scope_profile NOT GLOB '*[^a-z0-9_.]*'),
    epoch INTEGER NOT NULL CHECK (typeof(epoch) = 'integer' AND epoch >= 1),
    generation INTEGER NOT NULL CHECK (typeof(generation) = 'integer' AND generation >= 1),
    -- UNIQUE over every row, revoked ones too: a revoked row may never name the
    -- key file of a live row, or the sweep that deletes a revoked row's key
    -- file would delete a live credential's key (plan review C3).
    key_id TEXT NOT NULL UNIQUE CHECK (typeof(key_id) = 'text' AND length(key_id) = 32 AND key_id NOT GLOB '*[^0-9a-f]*'),
    ciphertext BLOB CHECK (ciphertext IS NULL OR (typeof(ciphertext) = 'blob' AND length(ciphertext) BETWEEN 17 AND 8208)),
    nonce BLOB CHECK (nonce IS NULL OR (typeof(nonce) = 'blob' AND length(nonce) = 12)),
    state TEXT NOT NULL CHECK (typeof(state) = 'text' AND state IN ('active', 'revoked')),
    created_at TEXT NOT NULL CHECK (typeof(created_at) = 'text' AND length(created_at) = 30
        AND created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', created_at) IS substr(created_at, 1, 19)),
    last_used_at TEXT CHECK (last_used_at IS NULL OR (typeof(last_used_at) = 'text' AND length(last_used_at) = 30
        AND last_used_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', last_used_at) IS substr(last_used_at, 1, 19))),
    revoked_at TEXT CHECK (revoked_at IS NULL OR (typeof(revoked_at) = 'text' AND length(revoked_at) = 30
        AND revoked_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'
        AND strftime('%Y-%m-%dT%H:%M:%S', revoked_at) IS substr(revoked_at, 1, 19))),
    CHECK ((state = 'active' AND ciphertext IS NOT NULL AND nonce IS NOT NULL AND revoked_at IS NULL)
        OR (state = 'revoked' AND ciphertext IS NULL AND nonce IS NULL AND revoked_at IS NOT NULL)),
    CHECK ((kind = 'ai_key') = (integration IN ('anthropic', 'openai'))),
    -- One client secret per integration: it belongs to no account.
    CHECK (kind <> 'oauth_client' OR account_ref = '')
);

CREATE UNIQUE INDEX idx_credential_live ON integration_credentials(integration, kind, account_ref) WHERE state = 'active';

-- Gates. A gate is made at epoch 1, changes state with epoch +1 each time, and
-- is never deleted or renamed. Every comparison is NULL-safe (IS NOT): a NULL
-- on either side must not let a rule be skipped (plan review C3).
CREATE TRIGGER credential_gate_insert BEFORE INSERT ON integration_gates
WHEN NEW.epoch IS NOT 1 OR NEW.state IS NOT 'on' OR EXISTS (SELECT 1 FROM integration_gates WHERE integration IS NEW.integration OR rowid IS NEW.rowid)
BEGIN SELECT RAISE(ABORT, 'gate insert'); END;

-- An explicit or negative rowid is only knowable after the insert.
CREATE TRIGGER credential_gate_rowid AFTER INSERT ON integration_gates
WHEN NEW.rowid <= 0
BEGIN SELECT RAISE(ABORT, 'gate rowid'); END;

CREATE TRIGGER credential_gate_update BEFORE UPDATE ON integration_gates
WHEN NEW.integration IS NOT OLD.integration OR NEW.rowid IS NOT OLD.rowid OR NEW.state IS OLD.state
  OR NEW.epoch IS NOT OLD.epoch + 1
BEGIN SELECT RAISE(ABORT, 'gate update'); END;

CREATE TRIGGER credential_gate_delete BEFORE DELETE ON integration_gates
BEGIN SELECT RAISE(ABORT, 'gate delete'); END;

-- Revoking the gate clears every secret of that integration in the same
-- statement, and changes nothing else of a row (key_id and generation stay).
CREATE TRIGGER credential_gate_revoke AFTER UPDATE ON integration_gates
WHEN NEW.state = 'revoked'
BEGIN
    UPDATE integration_credentials SET state = 'revoked', ciphertext = NULL, nonce = NULL, revoked_at = NEW.changed_at
     WHERE integration = NEW.integration AND state = 'active';
END;

CREATE TRIGGER credential_insert BEFORE INSERT ON integration_credentials
WHEN NEW.state IS NOT 'active' OR NEW.generation IS NOT 1 OR NEW.last_used_at IS NOT NULL
  OR NOT EXISTS (SELECT 1 FROM integration_gates g WHERE g.integration IS NEW.integration AND g.state = 'on' AND g.epoch IS NEW.epoch)
  OR EXISTS (SELECT 1 FROM integration_credentials c
              WHERE c.id IS NEW.id OR c.uid IS NEW.uid OR c.key_id IS NEW.key_id
                 OR (c.state = 'active' AND c.integration IS NEW.integration AND c.kind IS NEW.kind AND c.account_ref IS NEW.account_ref))
BEGIN SELECT RAISE(ABORT, 'credential insert'); END;

CREATE TRIGGER credential_rowid AFTER INSERT ON integration_credentials
WHEN NEW.id <= 0 OR NEW.rowid <= 0
BEGIN SELECT RAISE(ABORT, 'credential rowid'); END;

CREATE TRIGGER credential_identity BEFORE UPDATE ON integration_credentials
WHEN NEW.id IS NOT OLD.id OR NEW.uid IS NOT OLD.uid OR NEW.integration IS NOT OLD.integration OR NEW.kind IS NOT OLD.kind
  OR NEW.account_ref IS NOT OLD.account_ref OR NEW.scope_profile IS NOT OLD.scope_profile OR NEW.epoch IS NOT OLD.epoch
  OR NEW.created_at IS NOT OLD.created_at
  -- A revoke clears the secret and nothing else: key_id and generation stay,
  -- so the sweep still knows which key file to delete.
  OR (NEW.state = 'revoked' AND (NEW.key_id IS NOT OLD.key_id OR NEW.generation IS NOT OLD.generation))
BEGIN SELECT RAISE(ABORT, 'credential identity'); END;

CREATE TRIGGER credential_final BEFORE UPDATE ON integration_credentials
WHEN OLD.state = 'revoked'
BEGIN SELECT RAISE(ABORT, 'credential final'); END;

-- A new secret or key is a new generation, only while the gate is on at the
-- row's own epoch.
CREATE TRIGGER credential_generation BEFORE UPDATE ON integration_credentials
WHEN NEW.state = 'active' AND (
     (NEW.generation IS OLD.generation AND (NEW.ciphertext IS NOT OLD.ciphertext OR NEW.nonce IS NOT OLD.nonce OR NEW.key_id IS NOT OLD.key_id))
  OR (NEW.generation IS NOT OLD.generation AND (NEW.generation IS NOT OLD.generation + 1 OR NEW.ciphertext IS OLD.ciphertext OR NEW.nonce IS OLD.nonce
      OR NOT EXISTS (SELECT 1 FROM integration_gates g WHERE g.integration IS NEW.integration AND g.state = 'on' AND g.epoch IS NEW.epoch)))
  OR (NEW.key_id IS NOT OLD.key_id AND EXISTS (SELECT 1 FROM integration_credentials c WHERE c.key_id IS NEW.key_id)))
BEGIN SELECT RAISE(ABORT, 'credential generation'); END;

CREATE TRIGGER credential_delete BEFORE DELETE ON integration_credentials
BEGIN SELECT RAISE(ABORT, 'credential delete'); END;
