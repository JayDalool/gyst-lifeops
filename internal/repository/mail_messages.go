package repository

import (
	"context"
	"database/sql"
	"time"

	"lifeops-tracker/internal/clock"
)

// MailStore is the Secretary's stored unread count of a mail account, in
// data/sync.db (GYST-308, ADR 0002). It has its own database handle and never
// touches lifeops.db. A count and a time are kept, and, under the owner's
// standing authorization (GYST-323), four header fields: see the migrations.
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
	return s.purge(ctx, `integration = ?`, integration)
}

// purge deletes from both mail tables in one transaction, so a count never
// outlives its headers or the other way round (GYST-323).
func (s *MailStore) purge(ctx context.Context, where string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"mail_sync", "mail_headers"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+where, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PurgeAccount removes the rows of one account_ref (Disconnect, reconnect, sweep).
func (s *MailStore) PurgeAccount(ctx context.Context, integration, ref string) error {
	return s.purge(ctx, `integration = ? AND account_ref = ?`, integration, ref)
}

// MailKey names one stored account.
type MailKey struct{ Integration, AccountRef string }

// Keys lists every (integration, account_ref) that has a count or headers, for the sweep that
// removes what has no account left.
func (s *MailStore) Keys(ctx context.Context) ([]MailKey, error) {
	// The union: a header-only orphan (a count purge that failed half way cannot
	// happen, but a restore or a reset can) is swept as well.
	q, err := s.db.QueryContext(ctx, `SELECT integration, account_ref FROM mail_sync UNION SELECT integration, account_ref FROM mail_headers`)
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

// ---- headers and the switch (GYST-323) ---------------------------------------

// MailHeaderCap is how many of the latest Inbox messages are kept per account.
const MailHeaderCap = 50

// Caps in runes, applied when a header is stored.
const (
	MailSenderCap  = 160
	MailSubjectCap = 120
)

// capRunes cuts s to n runes, never in the middle of one.
func capRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// MailHeader is the four stored fields of one message and nothing else.
type MailHeader struct {
	Sender, Subject string
	Received        time.Time
	Unread          bool
}

// MailSwitchOn reads the mail switch. A missing row is Off, and so is any value
// but 1: the switch fails closed.
func (s *MailStore) MailSwitchOn(ctx context.Context) (bool, error) {
	return mailSwitchOn(ctx, s.db)
}

type mailRowQuerier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func mailSwitchOn(ctx context.Context, q mailRowQuerier) (bool, error) {
	var v int
	err := q.QueryRowContext(ctx, `SELECT on_flag FROM mail_ai_switch WHERE id = 1`).Scan(&v)
	switch {
	case err == sql.ErrNoRows:
		return false, nil
	case err != nil:
		return false, err
	}
	return v == 1, nil
}

// SetMailSwitch writes the switch. Off deletes every stored header in the same
// transaction (the counts stay); On changes nothing else.
func (s *MailStore) SetMailSwitch(ctx context.Context, on bool, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	v := 0
	if on {
		v = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail_ai_switch (id, on_flag, changed_at) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET on_flag = excluded.on_flag, changed_at = excluded.changed_at`, v, clock.FormatInstant(at)); err != nil {
		return err
	}
	if !on {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_headers`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MailSwitchRow says whether a switch row exists at all (and its value).
func (s *MailStore) MailSwitchRow(ctx context.Context) (on, has bool, err error) {
	var v int
	err = s.db.QueryRowContext(ctx, `SELECT on_flag FROM mail_ai_switch WHERE id = 1`).Scan(&v)
	switch {
	case err == sql.ErrNoRows:
		return false, false, nil
	case err != nil:
		return false, false, err
	}
	return v == 1, true, nil
}

// SeedMailSwitchOn writes On only when no switch row exists, so a first connect
// turns mail on (Jay's "keep it on") and a reconnect never overwrites an
// explicit Off.
func (s *MailStore) SeedMailSwitchOn(ctx context.Context, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO mail_ai_switch (id, on_flag, changed_at) VALUES (1, 1, ?)`, clock.FormatInstant(at))
	return err
}

// ReplaceSnapshot stores the count and, only when the switch is On at the moment
// of the write, the account's headers, all in ONE transaction. The switch is read
// inside the transaction, so an Off that committed first leaves no header behind.
// At most MailHeaderCap rows are kept; the old rows are replaced as a whole.
func (s *MailStore) ReplaceSnapshot(ctx context.Context, integration, ref string, unread int, more bool, rows []MailHeader, syncedAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	m := 0
	if more {
		m = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO mail_sync (integration, account_ref, synced_at, unread_count, unread_more) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (integration, account_ref) DO UPDATE SET synced_at = excluded.synced_at, unread_count = excluded.unread_count, unread_more = excluded.unread_more`,
		integration, ref, clock.FormatInstant(syncedAt), unread, m); err != nil {
		return err
	}
	on, err := mailSwitchOn(ctx, tx)
	if err != nil {
		return err
	}
	if on && rows != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_headers WHERE integration = ? AND account_ref = ?`, integration, ref); err != nil {
			return err
		}
		if len(rows) > MailHeaderCap {
			rows = rows[:MailHeaderCap]
		}
		for i, r := range rows {
			// The caps hold whatever the reader passed (GYST-323 security review).
			r.Sender, r.Subject = capRunes(r.Sender, MailSenderCap), capRunes(r.Subject, MailSubjectCap)
			u := 0
			if r.Unread {
				u = 1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO mail_headers (integration, account_ref, position, received_at, sender, subject, unread) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				integration, ref, i+1, clock.FormatInstant(r.Received), r.Sender, r.Subject, u); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ListHeaders returns the account's stored headers, newest first, up to limit,
// optionally only the unread ones, and the time of the sync they came from. Both
// are read in one read transaction, so they always belong together (GYST-321);
// ok is false before the first sync. Callers other than the Secretary's
// list_mail adapter are refused by a guard test (GYST-323): no job, brief,
// export or log path may read them.
func (s *MailStore) ListHeaders(ctx context.Context, integration, ref string, limit int, unreadOnly bool) (out []MailHeader, at time.Time, ok bool, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, time.Time{}, false, err
	}
	defer tx.Rollback()
	var syncedAt string
	switch err := tx.QueryRowContext(ctx, `SELECT synced_at FROM mail_sync WHERE integration = ? AND account_ref = ?`, integration, ref).Scan(&syncedAt); {
	case err == sql.ErrNoRows:
		return nil, time.Time{}, false, nil
	case err != nil:
		return nil, time.Time{}, false, err
	}
	if at, err = clock.ParseInstant(syncedAt); err != nil {
		return nil, time.Time{}, false, err
	}
	q := `SELECT received_at, sender, subject, unread FROM mail_headers WHERE integration = ? AND account_ref = ?`
	if unreadOnly {
		q += ` AND unread = 1`
	}
	q += ` ORDER BY position LIMIT ?`
	rows, err := tx.QueryContext(ctx, q, integration, ref, limit)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var h MailHeader
		var recv string
		var u int
		if err := rows.Scan(&recv, &h.Sender, &h.Subject, &u); err != nil {
			return nil, time.Time{}, false, err
		}
		if h.Received, err = clock.ParseInstant(recv); err != nil {
			return nil, time.Time{}, false, err
		}
		h.Unread = u == 1
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, false, err
	}
	return out, at, true, nil
}
