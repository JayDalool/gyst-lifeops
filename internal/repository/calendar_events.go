package repository

import (
	"context"
	"database/sql"
	"time"

	"lifeops-tracker/internal/clock"
)

// CalendarStore is the Secretary's stored copy of calendar events, in data/sync.db
// (GYST-270, ADR 0002). It has its own database handle and never touches
// lifeops.db. Only the fields the brief needs are kept; see the migration.
type CalendarStore struct{ db *sql.DB }

// NewCalendarStore wraps an opened sync.db.
func NewCalendarStore(database *sql.DB) *CalendarStore { return &CalendarStore{db: database} }

// CalendarRow is one stored event. Start and End are UTC instants.
type CalendarRow struct {
	ID         string
	Start, End time.Time
	AllDay     bool
	Busy       bool
	Title      string
}

// ReplaceWindow swaps the account's whole stored window for rows in one
// transaction: an event Google no longer returns is gone, a repeat of the same
// answer changes nothing, and a failure leaves the old rows and synced-at.
func (s *CalendarStore) ReplaceWindow(ctx context.Context, integration, ref string, rows []CalendarRow, syncedAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM calendar_events WHERE integration = ? AND account_ref = ?`, integration, ref); err != nil {
		return err
	}
	for _, r := range rows {
		all, busy := 0, 0
		if r.AllDay {
			all = 1
		}
		if r.Busy {
			busy = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO calendar_events (integration, account_ref, event_id, starts_at, ends_at, all_day, busy, title)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, integration, ref, r.ID, clock.FormatInstant(r.Start), clock.FormatInstant(r.End), all, busy, r.Title); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO calendar_sync (integration, account_ref, synced_at) VALUES (?, ?, ?)
		ON CONFLICT (integration, account_ref) DO UPDATE SET synced_at = excluded.synced_at`, integration, ref, clock.FormatInstant(syncedAt)); err != nil {
		return err
	}
	return tx.Commit()
}

// Day returns the account's events that overlap [from, to) and the time of the
// sync they came from, in one read transaction, so the two always belong
// together (GYST-164). Never synced gives no rows and the zero time.
func (s *CalendarStore) Day(ctx context.Context, integration, ref string, from, to time.Time) ([]CalendarRow, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, time.Time{}, err
	}
	defer tx.Rollback()
	var syncedAt time.Time
	var at string
	switch err := tx.QueryRowContext(ctx, `SELECT synced_at FROM calendar_sync WHERE integration = ? AND account_ref = ?`, integration, ref).Scan(&at); {
	case err == sql.ErrNoRows:
	case err != nil:
		return nil, time.Time{}, err
	default:
		if syncedAt, err = clock.ParseInstant(at); err != nil {
			return nil, time.Time{}, err
		}
	}
	f, t := clock.FormatInstant(from), clock.FormatInstant(to)
	q, err := tx.QueryContext(ctx, `SELECT event_id, starts_at, ends_at, all_day, busy, title FROM calendar_events
		WHERE integration = ? AND account_ref = ? AND starts_at < ? AND (ends_at > ? OR starts_at >= ?)
		ORDER BY starts_at, ends_at, event_id`, integration, ref, t, f, f)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer q.Close()
	var out []CalendarRow
	for q.Next() {
		var r CalendarRow
		var st, en string
		var all, busy int
		if err := q.Scan(&r.ID, &st, &en, &all, &busy, &r.Title); err != nil {
			return nil, time.Time{}, err
		}
		if r.Start, err = clock.ParseInstant(st); err != nil {
			return nil, time.Time{}, err
		}
		if r.End, err = clock.ParseInstant(en); err != nil {
			return nil, time.Time{}, err
		}
		r.AllDay, r.Busy = all == 1, busy == 1
		out = append(out, r)
	}
	return out, syncedAt, q.Err()
}

// PurgeIntegration removes every row of one integration (a revoke).
func (s *CalendarStore) PurgeIntegration(ctx context.Context, integration string) error {
	return s.purge(ctx, `integration = ?`, integration)
}

// PurgeAccount removes the rows of one account_ref (Disconnect, reconnect, sweep).
func (s *CalendarStore) PurgeAccount(ctx context.Context, integration, ref string) error {
	return s.purge(ctx, `integration = ? AND account_ref = ?`, integration, ref)
}

func (s *CalendarStore) purge(ctx context.Context, where string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"calendar_events", "calendar_sync"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+where, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CalendarKey names one stored account.
type CalendarKey struct{ Integration, AccountRef string }

// Keys lists every (integration, account_ref) that has events or a synced-at,
// for the sweep that removes what has no account left.
func (s *CalendarStore) Keys(ctx context.Context) ([]CalendarKey, error) {
	q, err := s.db.QueryContext(ctx, `SELECT integration, account_ref FROM calendar_events UNION SELECT integration, account_ref FROM calendar_sync`)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var out []CalendarKey
	for q.Next() {
		var k CalendarKey
		if err := q.Scan(&k.Integration, &k.AccountRef); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, q.Err()
}
