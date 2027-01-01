package repository

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// DeleteAuditEventsBefore removes rows with at strictly before cutoff (a row
// exactly at the cutoff stays). actions narrows the delete: include=true
// deletes only those actions, include=false deletes every action except
// those. include=true with no actions deletes nothing. cutoff must be a
// stored-instant string (clock.FormatInstant); an empty one is refused so the
// statement can never match every row. Action names are bound parameters.
func (r *Repository) DeleteAuditEventsBefore(ctx context.Context, cutoff string, actions []string, include bool) (int64, error) {
	if cutoff == "" {
		return 0, errors.New("audit delete: empty cutoff")
	}
	query := "DELETE FROM audit_events WHERE at < ?"
	args := []any{cutoff}
	if len(actions) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(actions)), ",")
		if include {
			query += " AND action IN (" + marks + ")"
		} else {
			query += " AND action NOT IN (" + marks + ")"
		}
		for _, a := range actions {
			args = append(args, a)
		}
	} else if include {
		return 0, nil
	}
	res, err := r.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// auditPruneBatch bounds one transaction, so a large backlog never holds the
// write lock for long (GYST-202 R0).
const auditPruneBatch = 2000

// auditPruneGap is the pause between two full batches. Without it a 200,000-row
// backlog runs 100 transactions back to back and the writer busy-loops on
// SQLITE_BUSY while other writers wait their turn (GYST-202 R0, Jay's Q506
// answer: add a short pause between the batches).
const auditPruneGap = 10 * time.Millisecond

// auditPrunePause waits one gap or until ctx ends. A variable so a test can count
// the pauses instead of timing them.
var auditPrunePause = func(ctx context.Context) error {
	t := time.NewTimer(auditPruneGap)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// PruneAuditBatches deletes audit rows that are old by the running-time
// counter, or old by the counter's near mark and by `at` as well, in batches of
// 2,000 ids, one transaction each. actions and include narrow it as in
// DeleteAuditEventsBefore. seen nil means the real counter: with none usable
// the first batch fails and nothing is deleted. period is the retention.
func (r *Repository) PruneAuditBatches(ctx context.Context, cutoff string, actions []string, include bool, period time.Duration, seen RunBounds) (int64, error) {
	if cutoff == "" {
		return 0, errors.New("audit delete: empty cutoff")
	}
	if include && len(actions) == 0 {
		return 0, nil
	}
	if seen == nil {
		seen = runBounds
	}
	var total int64
	for {
		var n int64
		err := r.immediateTx(ctx, func(c *sql.Conn) error {
			sure, near, err := seen(ctx, c, "audit", period)
			if err != nil {
				return err
			}
			q := `DELETE FROM audit_events WHERE id IN (SELECT id FROM audit_events WHERE (id <= ? OR (id <= ? AND at < ?))`
			args := []any{sure, near, cutoff}
			if len(actions) > 0 {
				if include {
					q += " AND action IN ("
				} else {
					q += " AND action NOT IN ("
				}
				q += strings.TrimSuffix(strings.Repeat("?,", len(actions)), ",") + ")"
				for _, a := range actions {
					args = append(args, a)
				}
			}
			res, err := c.ExecContext(ctx, q+` ORDER BY id LIMIT `+strconv.Itoa(auditPruneBatch)+`)`, args...)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		total += n
		if err != nil || n < auditPruneBatch {
			return total, err
		}
		if err := auditPrunePause(ctx); err != nil {
			return total, err
		}
	}
}

// AuditEvent is one row of audit_events (GYST-VN-005). The service layer
// validates and sanitises it; this type is storage only.
type AuditEvent struct {
	ID        int64
	At        string
	ActorType string
	ActorRef  string
	Ingress   string
	Action    string
	TargetRef string
	Outcome   string
	Detail    string
	RequestID string
}

// InsertAuditEvent stores exactly one row. The SQL CHECKs are the backstop
// behind the service-layer validation.
//
// It takes its turn in the write queue like the prune's batches do (GYST-369 L5).
// A bare insert waits on SQLite's busy timer, which polls with growing sleeps and
// has no order, so it can miss every 10 ms gap between two prune batches for the
// whole 5 s and lose a sign-in row with SQLITE_BUSY.
func (r *Repository) InsertAuditEvent(ctx context.Context, e AuditEvent) error {
	return r.immediateTx(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, `INSERT INTO audit_events
		(at, actor_type, actor_ref, ingress, action, target_ref, outcome, detail, request_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.At, e.ActorType, e.ActorRef, e.Ingress, e.Action, e.TargetRef, e.Outcome, e.Detail, e.RequestID)
		return err
	})
}

// InsertAuditEventTx is InsertAuditEvent on the caller's transaction, so the
// audit row of a confirmed action commits or rolls back with the action itself
// (GYST-269) and never waits as a second writer.
func (r *Repository) InsertAuditEventTx(tx *sql.Tx, e AuditEvent) error {
	_, err := tx.Exec(`INSERT INTO audit_events
		(at, actor_type, actor_ref, ingress, action, target_ref, outcome, detail, request_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.At, e.ActorType, e.ActorRef, e.Ingress, e.Action, e.TargetRef, e.Outcome, e.Detail, e.RequestID)
	return err
}

// RecentAuditEvents returns up to limit rows, newest first by at then id.
func (r *Repository) RecentAuditEvents(ctx context.Context, limit int) ([]AuditEvent, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, at, actor_type, actor_ref, ingress, action,
		target_ref, outcome, detail, request_id
		FROM audit_events ORDER BY at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEvent{}
	for rows.Next() {
		var e AuditEvent
		if err := rows.Scan(&e.ID, &e.At, &e.ActorType, &e.ActorRef, &e.Ingress, &e.Action,
			&e.TargetRef, &e.Outcome, &e.Detail, &e.RequestID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestAuditEventAt returns the newest `at`, or "" when the table is empty.
func (r *Repository) LatestAuditEventAt(ctx context.Context) (string, error) {
	var at sql.NullString
	if err := r.db.QueryRowContext(ctx, "SELECT MAX(at) FROM audit_events").Scan(&at); err != nil {
		return "", err
	}
	return at.String, nil
}
