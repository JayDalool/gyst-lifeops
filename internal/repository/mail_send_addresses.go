package repository

import (
	"context"
	"database/sql"
)

// The new-address cap of GYST-322 (M22: at most 5 new addresses a day). Rows
// hold a keyed HMAC of the address, never the address.

// KnownSendAddresses returns which of the given MACs were already sent to.
func (r *Repository) KnownSendAddresses(ctx context.Context, macs []string) (map[string]bool, error) {
	known := map[string]bool{}
	for _, m := range macs {
		var one int
		err := r.db.QueryRowContext(ctx, `SELECT 1 FROM mail_send_addresses WHERE addr_mac = ?`, m).Scan(&one)
		switch {
		case err == nil:
			known[m] = true
		case err == sql.ErrNoRows:
		default:
			return nil, err
		}
	}
	return known, nil
}

// CountNewSendAddresses counts addresses first sent to at or after since.
func (r *Repository) CountNewSendAddresses(ctx context.Context, since string) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_send_addresses WHERE first_sent_at >= ?`, since).Scan(&n)
	return n, err
}

// AddSendAddressesTx records addresses on the attempt's transaction; a known
// one keeps its first date.
func (r *Repository) AddSendAddressesTx(tx *sql.Tx, macs []string, now string) error {
	for _, m := range macs {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO mail_send_addresses (addr_mac, first_sent_at) VALUES (?, ?)`, m, now); err != nil {
			return err
		}
	}
	return nil
}
