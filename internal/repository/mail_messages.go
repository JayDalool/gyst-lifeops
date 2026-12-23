package repository

import (
	"context"
	"database/sql"
	"time"

	"lifeops-tracker/internal/clock"
)

// MailStore is the Secretary's stored unread count of a mail account, in
// data/sync.db (GYST-308, ADR 0002). It has its own database handle and never
// touches lifeops.db. Only a count and a time are kept: see the migration.
type MailStore struct{ db *sql.DB }

// NewMailStore wraps an opened sync.db.
func NewMailStore(database *sql.DB) *MailStore { return &MailStore{db: database} }

// MailCount is the stored answer: unread messages, up to a cap, and whether the
// Inbox held more than that.
type MailCount struct {
	Unread int
	More   bool
	At     time.Time
}

// ReplaceCount stores the account's count and synced-at in one statement, so the
// two always belong together. A repeat of the same answer changes nothing but
// the time.
func (s *MailStore) ReplaceCount(ctx context.Context, integration, ref string, unread int, more bool, syncedAt time.Time) error {
	m := 0
	if more {
		m = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO mail_sync (integration, account_ref, synced_at, unread_count, unread_more) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (integration, account_ref) DO UPDATE SET synced_at = excluded.synced_at, unread_count = excluded.unread_count, unread_more = excluded.unread_more`,
		integration, ref, clock.FormatInstant(syncedAt), unread, m)
	return err
}

// Count returns the account's stored count; ok is false when it never synced.
func (s *MailStore) Count(ctx context.Context, integration, ref string) (c MailCount, ok bool, err error) {
	var at string
	var more int
	err = s.db.QueryRowContext(ctx, `SELECT synced_at, unread_count, unread_more FROM mail_sync WHERE integration = ? AND account_ref = ?`,
		integration, ref).Scan(&at, &c.Unread, &more)
	switch {
	case err == sql.ErrNoRows:
		return MailCount{}, false, nil
	case err != nil:
		return MailCount{}, false, err
	}
	if c.At, err = clock.ParseInstant(at); err != nil {
		return MailCount{}, false, err
	}
	c.More = more == 1
	return c, true, nil
}

// PurgeIntegration removes every row of one integration (a revoke).
func (s *MailStore) PurgeIntegration(ctx context.Context, integration string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mail_sync WHERE integration = ?`, integration)
	return err
}

// PurgeAccount removes the rows of one account_ref (Disconnect, reconnect, sweep).
func (s *MailStore) PurgeAccount(ctx context.Context, integration, ref string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mail_sync WHERE integration = ? AND account_ref = ?`, integration, ref)
	return err
}

// MailKey names one stored account.
type MailKey struct{ Integration, AccountRef string }

// Keys lists every (integration, account_ref) that has a count, for the sweep that
// removes what has no account left.
func (s *MailStore) Keys(ctx context.Context) ([]MailKey, error) {
	q, err := s.db.QueryContext(ctx, `SELECT integration, account_ref FROM mail_sync`)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var out []MailKey
	for q.Next() {
		var k MailKey
		if err := q.Scan(&k.Integration, &k.AccountRef); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, q.Err()
}
