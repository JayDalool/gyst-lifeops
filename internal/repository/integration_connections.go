package repository

import (
	"context"
	"database/sql"
	"errors"
)

// Non-secret facts of an integration (GYST-290, child B of GYST-277). The table
// is keyed (integration, account_ref): account_ref '' is the grant row (OAuth
// client ID, API base), a 32-hex ref is one connected account (child C). B
// reads and writes the grant row only, and every statement names account_ref
// = '' so an account row written by C is never touched by the client-ID calls.
// No secret lives here: the client secret is in integration_client_secrets.

// ConnectionGrant is the grant row of one integration.
type ConnectionGrant struct {
	Integration string
	ClientID    string // "" when none is saved
	APIBase     string
	UpdatedAt   string
}

// GetConnectionGrant returns the grant row or nil when none was ever written.
func (r *Repository) GetConnectionGrant(ctx context.Context, integration string) (*ConnectionGrant, error) {
	var g ConnectionGrant
	var id, base sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT integration, client_id, api_base, updated_at
		FROM integration_connections WHERE integration = ? AND account_ref = ''`, integration).
		Scan(&g.Integration, &id, &base, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	g.ClientID, g.APIBase = id.String, base.String
	return &g, err
}

// UpsertClientID saves the OAuth client ID on the grant row. updatedAt is a
// clock.FormatInstant value from the caller.
func (r *Repository) UpsertClientID(ctx context.Context, integration, clientID, updatedAt string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO integration_connections(integration, account_ref, client_id, updated_at)
			VALUES (?, '', ?, ?)
			ON CONFLICT(integration, account_ref) DO UPDATE SET client_id = excluded.client_id, updated_at = excluded.updated_at`,
			integration, clientID, updatedAt)
		return err
	})
}

// ClearClientID removes the client ID from the grant row. It is a no-op when
// the row does not exist, and it never touches an account row.
func (r *Repository) ClearClientID(ctx context.Context, integration, updatedAt string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE integration_connections SET client_id = NULL, updated_at = ?
			WHERE integration = ? AND account_ref = ''`, updatedAt, integration)
		return err
	})
}

// ConnectionAccount is one connected account of an integration (GYST-291). It
// has no address column on purpose: display_label stays NULL on every row
// (rule (d), CTO 2026-12-21), so nothing here can carry or return one.
type ConnectionAccount struct {
	Integration     string
	AccountRef      string
	Label           string
	ExternalRef     string // "h1:" + hex HMAC; "" when none
	LastTestAt      string
	LastTestOutcome string
	LastErrorCode   string
	WriteMode       string // "off" or "ask" (GYST-325); "off" on every new row
	UpdatedAt       string
}

const accountColumns = `integration, account_ref, account_label, external_ref, last_test_at, last_test_outcome, last_error_code, write_mode, updated_at`

func scanAccount(sc interface{ Scan(...any) error }) (ConnectionAccount, error) {
	var a ConnectionAccount
	var ext, at, out, code sql.NullString
	err := sc.Scan(&a.Integration, &a.AccountRef, &a.Label, &ext, &at, &out, &code, &a.WriteMode, &a.UpdatedAt)
	a.ExternalRef, a.LastTestAt, a.LastTestOutcome, a.LastErrorCode = ext.String, at.String, out.String, code.String
	return a, err
}

// ListAccounts returns the account rows of an integration, by label.
func (r *Repository) ListAccounts(ctx context.Context, integration string) ([]ConnectionAccount, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+accountColumns+` FROM integration_connections
		WHERE integration = ? AND account_ref <> '' ORDER BY account_label`, integration)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConnectionAccount
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAccountByLabel returns the account row of a label, or nil.
func (r *Repository) GetAccountByLabel(ctx context.Context, integration, label string) (*ConnectionAccount, error) {
	a, err := scanAccount(r.db.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM integration_connections
		WHERE integration = ? AND account_ref <> '' AND account_label = ?`, integration, label))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// InsertAccount makes the row of a new label with its ref and label only. The
// credential comes next; a failure between leaves a row that shows "Not
// connected", and the next connect of that label reuses its ref.
func (r *Repository) InsertAccount(ctx context.Context, integration, ref, label, at string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO integration_connections(integration, account_ref, account_label, updated_at)
			VALUES (?, ?, ?, ?)`, integration, ref, label, at)
		return err
	})
}

// SetAccountConnected records a finished connect or a good test: the HMAC (or
// "" to leave it), the ok outcome and the time, and sets the fixed error code
// ("" clears it). A connect that must leave a note (scope_unreported) passes it
// here so the connected state and the note are one write.
func (r *Repository) SetAccountConnected(ctx context.Context, integration, ref, externalRef, errorCode, at string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		// A connect that swaps the account behind a label (a different external_ref)
		// puts the send permission back to 'off': what Jay allowed was for the
		// old mailbox. The same account again keeps it. Both CASEs read the old row.
		_, err := conn.ExecContext(ctx, `UPDATE integration_connections
			SET write_mode = CASE WHEN ? <> '' AND COALESCE(external_ref, '') <> ? THEN 'off' ELSE write_mode END,
			    external_ref = CASE WHEN ? = '' THEN external_ref ELSE ? END,
			    last_test_at = ?, last_test_outcome = 'ok', last_error_code = NULLIF(?, ''), updated_at = ?
			WHERE integration = ? AND account_ref = ?`, externalRef, externalRef, externalRef, externalRef, at, errorCode, at, integration, ref)
		return err
	})
}

// SetAccountStatus records a test or refresh outcome ('reconnect',
// 'scope_missing', 'unreachable' or 'ok') and a fixed error code ("" clears it).
func (r *Repository) SetAccountStatus(ctx context.Context, integration, ref, outcome, errorCode, at string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE integration_connections
			SET last_test_at = ?, last_test_outcome = ?, last_error_code = NULLIF(?, ''), updated_at = ?
			WHERE integration = ? AND account_ref = ?`, at, outcome, errorCode, at, integration, ref)
		return err
	})
}

// DeleteAccount removes one account row. B's migration has no delete trigger
// on this table; a disconnected label later gets a new ref.
func (r *Repository) DeleteAccount(ctx context.Context, integration, ref string) error {
	return r.immediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `DELETE FROM integration_connections
			WHERE integration = ? AND account_ref = ? AND account_ref <> ''`, integration, ref)
		return err
	})
}

// SetAccountWriteMode sets the send permission of one account row to 'off' or
// 'ask'. The grant row (the one with no account ref) is never touched: its mode stays 'off'
// (the table's CHECK) because the permission is per account. It reports whether
// a row changed.
func (r *Repository) SetAccountWriteMode(ctx context.Context, integration, ref, mode, at string) (bool, error) {
	if (mode != "off" && mode != "ask") || ref == "" {
		return false, errors.New("write mode invalid")
	}
	changed := false
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE integration_connections SET write_mode = ?, updated_at = ?
			WHERE integration = ? AND account_ref = ?`, mode, at, integration, ref)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		changed = n == 1
		return err
	})
	return changed, err
}
