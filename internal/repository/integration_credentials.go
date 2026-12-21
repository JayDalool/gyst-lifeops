package repository

import (
	"context"
	"database/sql"
	"errors"
)

// Integration credential store (GYST-201 K1). Rows hold ciphertext only; the
// key of a row is a file, never a column. The SQL triggers in the migration
// are the backstop: this layer still compares epoch, generation and state on
// every write, so a late writer changes nothing and learns it from 0 rows.

// ErrCredentialConflict: a compare-and-set matched no row (a revoke, a
// refresh or a rotation got there first). The caller drops what it held.
var ErrCredentialConflict = errors.New("credential changed under the writer")

type GateRow struct {
	Integration string
	State       string // "on" or "revoked"
	Epoch       int64
	ChangedAt   string
}

type CredentialRow struct {
	ID          int64
	UID         string
	Integration string
	Kind        string
	AccountRef  string
	Scope       string
	Epoch       int64
	Generation  int64
	KeyID       string
	Ciphertext  []byte // nil once revoked
	Nonce       []byte
	State       string // "active" or "revoked"
	CreatedAt   string
	LastUsedAt  string
	RevokedAt   string
}

const credentialColumns = `id, uid, integration, kind, account_ref, scope_profile, epoch, generation, key_id,
	ciphertext, nonce, state, created_at, last_used_at, revoked_at`

// KindOAuthClient is the kind of an OAuth client secret (GYST-290). Its rows
// live in integration_client_secrets, which has no kind and no account_ref
// column: the kind is always this and the account is always ”. Every read of
// that table projects both, so scanCredential and the sealed binding (which
// covers kind and account) see the same row shape as any other credential.
const KindOAuthClient = "oauth_client"

const clientColumns = `id, uid, integration, 'oauth_client' AS kind, '' AS account_ref, scope_profile, epoch, generation, key_id,
	ciphertext, nonce, state, created_at, last_used_at, revoked_at`

func credentialTable(kind string) string {
	if kind == KindOAuthClient {
		return "integration_client_secrets"
	}
	return "integration_credentials"
}

func scanCredential(s scanner) (CredentialRow, error) {
	var c CredentialRow
	var used, revoked sql.NullString
	err := s.Scan(&c.ID, &c.UID, &c.Integration, &c.Kind, &c.AccountRef, &c.Scope, &c.Epoch, &c.Generation, &c.KeyID,
		&c.Ciphertext, &c.Nonce, &c.State, &c.CreatedAt, &used, &revoked)
	c.LastUsedAt, c.RevokedAt = used.String, revoked.String
	return c, err
}

// GetGate returns the gate or nil when the integration never had one.
func (r *Repository) GetGate(ctx context.Context, integration string) (*GateRow, error) {
	var g GateRow
	err := r.db.QueryRowContext(ctx, `SELECT integration, state, epoch, changed_at FROM integration_gates WHERE integration = ?`, integration).
		Scan(&g.Integration, &g.State, &g.Epoch, &g.ChangedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &g, err
}

// ListGates returns every gate, by name.
func (r *Repository) ListGates(ctx context.Context) ([]GateRow, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT integration, state, epoch, changed_at FROM integration_gates ORDER BY integration`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GateRow
	for rows.Next() {
		var g GateRow
		if err := rows.Scan(&g.Integration, &g.State, &g.Epoch, &g.ChangedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// EnsureGate makes the gate at epoch 1, state on, when none exists, and
// returns the gate as it is.
func (r *Repository) EnsureGate(ctx context.Context, integration, at string) (GateRow, error) {
	var out GateRow
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `SELECT integration, state, epoch, changed_at FROM integration_gates WHERE integration = ?`, integration).
			Scan(&out.Integration, &out.State, &out.Epoch, &out.ChangedAt)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO integration_gates (integration, state, epoch, changed_at) VALUES (?, 'on', 1, ?)`, integration, at); err != nil {
			return err
		}
		out = GateRow{Integration: integration, State: "on", Epoch: 1, ChangedAt: at}
		return nil
	})
	return out, err
}

// SetGateState is the one gate statement: state flips and the epoch goes up
// by one. Going to "revoked" clears every secret of the integration in the
// same statement (trigger). It reports false when the gate already had that
// state, and changes nothing then.
func (r *Repository) SetGateState(ctx context.Context, integration, state, at string) (bool, error) {
	changed := false
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE integration_gates SET state = ?, epoch = epoch + 1, changed_at = ?
			WHERE integration = ? AND state <> ?`, state, at, integration, state)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		changed = n > 0
		return err
	})
	return changed, err
}

// InsertCredential stores a new row (generation 1) while the gate is on at
// row.Epoch. The key file must already be on disk and synced.
func (r *Repository) InsertCredential(ctx context.Context, row CredentialRow) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		return insertCredentialRow(ctx, conn, row)
	})
}

// insertCredentialRow routes by kind. The sibling table has no kind or
// account_ref column; a client row with an account is a caller bug, refused.
func insertCredentialRow(ctx context.Context, conn *sql.Conn, row CredentialRow) error {
	if row.Kind == KindOAuthClient {
		if row.AccountRef != "" {
			return errors.New("client secret row with an account")
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO integration_client_secrets
			(uid, integration, scope_profile, epoch, generation, key_id, ciphertext, nonce, state, created_at)
			VALUES (?, ?, ?, ?, 1, ?, ?, ?, 'active', ?)`,
			row.UID, row.Integration, row.Scope, row.Epoch, row.KeyID, row.Ciphertext, row.Nonce, row.CreatedAt)
		return err
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO integration_credentials
		(uid, integration, kind, account_ref, scope_profile, epoch, generation, key_id, ciphertext, nonce, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?, 'active', ?)`,
		row.UID, row.Integration, row.Kind, row.AccountRef, row.Scope, row.Epoch, row.KeyID, row.Ciphertext, row.Nonce, row.CreatedAt)
	return err
}

// GetActiveCredential returns the active row of (integration, kind, account) or nil.
func (r *Repository) GetActiveCredential(ctx context.Context, integration, kind, account string) (*CredentialRow, error) {
	if kind == KindOAuthClient {
		if account != "" {
			return nil, nil
		}
		c, err := scanCredential(r.db.QueryRowContext(ctx, `SELECT `+clientColumns+` FROM integration_client_secrets
			WHERE integration = ? AND state = 'active'`, integration))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return &c, err
	}
	c, err := scanCredential(r.db.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM integration_credentials
		WHERE integration = ? AND kind = ? AND account_ref = ? AND state = 'active'`, integration, kind, account))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

// GetCredentialByUID returns the row in any state, or nil.
func (r *Repository) GetCredentialByUID(ctx context.Context, uid string) (*CredentialRow, error) {
	c, err := scanCredential(r.db.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM integration_credentials WHERE uid = ?`, uid))
	if errors.Is(err, sql.ErrNoRows) {
		// A uid lives in only one of the two tables (the migration's triggers
		// refuse a shared one), so the second lookup can't shadow the first.
		c, err = scanCredential(r.db.QueryRowContext(ctx, `SELECT `+clientColumns+` FROM integration_client_secrets WHERE uid = ?`, uid))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
	}
	return &c, err
}

// ListCredentials returns every row of both tables (any state), credentials
// first, each oldest first. Sweep, Allowed and the CLI list need the client
// secrets too, or their key files would show up as orphans.
func (r *Repository) ListCredentials(ctx context.Context) ([]CredentialRow, error) {
	var out []CredentialRow
	for _, q := range []string{
		`SELECT ` + credentialColumns + ` FROM integration_credentials ORDER BY id`,
		`SELECT ` + clientColumns + ` FROM integration_client_secrets ORDER BY id`,
	} {
		rows, err := r.db.QueryContext(ctx, q)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			c, err := scanCredential(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CommitSealed replaces the secret of a row with a new generation (and, for a
// rotation, a new key id) only if the row is still the one the caller read:
// same uid, generation, key id, epoch, active. ErrCredentialConflict means a
// revoke or another writer won; the caller drops the new value.
func (r *Repository) CommitSealed(ctx context.Context, old CredentialRow, newKeyID string, ciphertext, nonce []byte) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		table := credentialTable(old.Kind)
		res, err := conn.ExecContext(ctx, `UPDATE `+table+`
			SET ciphertext = ?, nonce = ?, generation = generation + 1, key_id = ?
			WHERE uid = ? AND generation = ? AND key_id = ? AND epoch = ? AND state = 'active'
			  AND EXISTS (SELECT 1 FROM integration_gates g WHERE g.integration = `+table+`.integration
			              AND g.state = 'on' AND g.epoch = `+table+`.epoch)`,
			ciphertext, nonce, newKeyID, old.UID, old.Generation, old.KeyID, old.Epoch)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrCredentialConflict
		}
		return nil
	})
}

// TouchCredential records the last use, rounded to the hour by the caller.
func (r *Repository) TouchCredential(ctx context.Context, uid, hour string) error {
	// A uid is in one table only, so the statement that misses changes nothing.
	for _, table := range []string{"integration_credentials", "integration_client_secrets"} {
		if _, err := r.db.ExecContext(ctx, `UPDATE `+table+` SET last_used_at = ?
			WHERE uid = ? AND state = 'active' AND (last_used_at IS NULL OR last_used_at < ?)`, hour, uid, hour); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceCredential ends the active row of the same (integration, kind,
// account) and inserts the new one in one transaction (a reconnect, or a
// connect with a changed scope profile). The old row is revoked in place: its
// secret is cleared, key_id and generation stay so the sweep can delete its
// key file. oldUID may be "" when there is none.
func (r *Repository) ReplaceCredential(ctx context.Context, oldUID, at string, row CredentialRow) error {
	return r.replaceCredential(ctx, oldUID, at, row, false)
}

// ReplaceCredentialClearingAIKey is ReplaceCredential plus, in the SAME
// transaction, the removal of the old ai_settings key columns (GYST-201 K5):
// there is never a moment with the key in both places, and a crash leaves
// either the old columns or the new row, never neither.
func (r *Repository) ReplaceCredentialClearingAIKey(ctx context.Context, oldUID, at string, row CredentialRow) error {
	return r.replaceCredential(ctx, oldUID, at, row, true)
}

// RevokeCredentialRow ends one active row in place (its secret is cleared; the
// key_id stays so the caller can delete the key file). It does not touch the
// gate: this is "remove the saved key", not the final revoke.
func (r *Repository) RevokeCredentialRow(ctx context.Context, uid, at string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		for _, table := range []string{"integration_credentials", "integration_client_secrets"} {
			if _, err := conn.ExecContext(ctx, `UPDATE `+table+`
				SET state = 'revoked', ciphertext = NULL, nonce = NULL, revoked_at = ?
				WHERE uid = ? AND state = 'active'`, at, uid); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *Repository) replaceCredential(ctx context.Context, oldUID, at string, row CredentialRow, clearAIKey bool) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		if clearAIKey && row.Kind == KindOAuthClient {
			return errors.New("client secret row cannot clear the AI key")
		}
		if clearAIKey {
			if _, err := conn.ExecContext(ctx, `UPDATE ai_settings SET key_ciphertext = NULL, key_nonce = NULL,
				key_saved_at = NULL, updated_at = ? WHERE id = 1 AND key_ciphertext IS NOT NULL`, at); err != nil {
				return err
			}
		}
		if oldUID != "" {
			res, err := conn.ExecContext(ctx, `UPDATE `+credentialTable(row.Kind)+`
				SET state = 'revoked', ciphertext = NULL, nonce = NULL, revoked_at = ?
				WHERE uid = ? AND state = 'active'`, at, oldUID)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				return ErrCredentialConflict
			}
		}
		return insertCredentialRow(ctx, conn, row)
	})
}

// SetGateStateAudited is SetGateState plus one audit row in the SAME
// transaction (plan review C4: the revoke transaction holds the gate, the
// rows and the audit, nothing else). The audit row is written only when the
// gate really changed. e.At is set to at.
func (r *Repository) SetGateStateAudited(ctx context.Context, integration, state, at string, e AuditEvent) (bool, error) {
	changed := false
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE integration_gates SET state = ?, epoch = epoch + 1, changed_at = ?
			WHERE integration = ? AND state <> ?`, state, at, integration, state)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		changed = true
		_, err = conn.ExecContext(ctx, `INSERT INTO audit_events
			(at, actor_type, actor_ref, ingress, action, target_ref, outcome, detail, request_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			at, e.ActorType, e.ActorRef, e.Ingress, e.Action, e.TargetRef, e.Outcome, e.Detail, e.RequestID)
		return err
	})
	return changed, err
}
