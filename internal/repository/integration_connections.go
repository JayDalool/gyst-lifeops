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
