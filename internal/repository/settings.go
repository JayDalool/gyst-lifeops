package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// GetSetting returns the value for key, or "" when the key is unset.
func (r *Repository) GetSetting(key string) (string, error) {
	var value string
	err := r.db.QueryRow(`SELECT setting_value FROM app_settings WHERE setting_key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

// SetSetting upserts a key/value.
func (r *Repository) SetSetting(key, value string) error {
	_, err := r.db.Exec(`INSERT INTO app_settings (setting_key, setting_value)
		VALUES (?, ?)
		ON CONFLICT(setting_key) DO UPDATE SET
			setting_value = excluded.setting_value,
			updated_at = CURRENT_TIMESTAMP`, key, value)
	return err
}

// DeleteSetting removes a key.
func (r *Repository) DeleteSetting(key string) error {
	_, err := r.db.Exec(`DELETE FROM app_settings WHERE setting_key = ?`, key)
	return err
}

// CalendarFeedChange is what ChangeCalendarFeed found and did (GYST-220).
type CalendarFeedChange string

const (
	CalendarFeedCreated    CalendarFeedChange = "create"
	CalendarFeedReplaced   CalendarFeedChange = "replace"
	CalendarFeedRevoked    CalendarFeedChange = "revoke"
	CalendarFeedAlreadyOff CalendarFeedChange = "already_off"
)

// ChangeCalendarFeed sets (newDigest not empty) or deletes (newDigest empty)
// the feed digest at key, and writes the audit row for what it found, in one
// BEGIN IMMEDIATE transaction (GYST-220 c2). The state is read inside the
// transaction, so two concurrent generates end as one create and one replace,
// never two creates. audit holds the already validated row for each possible
// result; a missing one, a failed write or a failed insert rolls everything
// back, so there is never a change without its row or a row without its change.
// A revoke that finds no feed changes nothing and still writes its row.
func (r *Repository) ChangeCalendarFeed(ctx context.Context, key, newDigest string, audit map[CalendarFeedChange]AuditEvent) (CalendarFeedChange, error) {
	var change CalendarFeedChange
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		var held string
		err := conn.QueryRowContext(ctx, `SELECT setting_value FROM app_settings WHERE setting_key = ?`, key).Scan(&held)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch {
		case newDigest != "" && !exists:
			change = CalendarFeedCreated
		case newDigest != "":
			change = CalendarFeedReplaced
		case exists:
			change = CalendarFeedRevoked
		default:
			change = CalendarFeedAlreadyOff
		}
		row, ok := audit[change]
		if !ok {
			return fmt.Errorf("calendar feed: no audit row for %s", change)
		}
		switch change {
		case CalendarFeedCreated, CalendarFeedReplaced:
			if _, err := conn.ExecContext(ctx, `INSERT INTO app_settings (setting_key, setting_value)
				VALUES (?, ?)
				ON CONFLICT(setting_key) DO UPDATE SET
					setting_value = excluded.setting_value,
					updated_at = CURRENT_TIMESTAMP`, key, newDigest); err != nil {
				return err
			}
		case CalendarFeedRevoked:
			if _, err := conn.ExecContext(ctx, `DELETE FROM app_settings WHERE setting_key = ?`, key); err != nil {
				return err
			}
		}
		return insertAuditEventConn(ctx, conn, row)
	})
	if err != nil {
		return "", err
	}
	return change, nil
}
