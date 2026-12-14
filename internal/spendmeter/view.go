package spendmeter

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"lifeops-tracker/internal/clock"
)

// Read-only views of the ledger for Settings and the Coach page (GYST-199, PR B).
// Nothing here writes; corrections go through Ledger.Correct.

// maxHeldListed bounds the held rows Settings lists.
const maxHeldListed = 50

// HeldRow is one ledger row whose charge is not known and still counts at its
// worst case: unclear, expired or held, with no correction yet.
type HeldRow struct {
	ID        int64
	Day       string // local date of the call, YYYY-MM-DD
	Agent     string
	Task      string
	Model     string
	HeldMicro int64
}

// Snapshot is what the Settings card shows. Every number is micro-USD.
type Snapshot struct {
	CountedMicro int64
	Level        Level
	// InFlight is the number of reservations still open and younger than the TTL.
	InFlight int
	// Held lists uncorrected held rows of this month and later, newest first.
	Held []HeldRow
	// Paused is true while the breaker refuses new calls.
	Paused bool
	// HasReading is true when at least one row has settled; LastAt is its local
	// date and LastMicro its settled amount.
	HasReading bool
	LastAt     string
	LastMicro  int64
	// AboveEstimate is true when a settled row of this month cost more than was
	// reserved, so counted spend is above the estimate the guard used.
	AboveEstimate bool
}

// Now is the ledger clock's current instant.
func (l *Ledger) Now() time.Time { return l.clock.Now() }

// Snapshot reads everything the card needs. An error means the ledger could not
// be read; the caller must then show no amount.
func (l *Ledger) Snapshot(ctx context.Context) (Snapshot, error) {
	var s Snapshot
	counted, err := l.Counted(ctx)
	if err != nil {
		return s, err
	}
	s.CountedMicro, s.Level = counted, LevelFor(counted)
	from := clock.FormatInstant(monthStart(l.clock))

	cutoff := clock.FormatInstant(l.clock.Now().UTC().Add(-reservationTTL))
	if err := l.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'reserved' AND created_at >= ?`, cutoff).Scan(&s.InFlight); err != nil {
		return s, err
	}

	rows, err := l.db.QueryContext(ctx, `SELECT l.id, l.agent, l.task, l.model, l.reserved_micro, l.created_at
		FROM `+countedFrom+`
		WHERE c.id IS NULL AND l.state IN ('unclear', 'expired', 'held') AND l.created_at >= ?
		ORDER BY l.id DESC LIMIT ?`, from, maxHeldListed)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var h HeldRow
		var created string
		if err := rows.Scan(&h.ID, &h.Agent, &h.Task, &h.Model, &h.HeldMicro, &created); err != nil {
			return s, err
		}
		h.Day = l.localDay(created)
		s.Held = append(s.Held, h)
	}
	if err := rows.Err(); err != nil {
		return s, err
	}

	var settledAt sql.NullString
	var settled sql.NullInt64
	err = l.db.QueryRowContext(ctx, `SELECT settled_at, settled_micro FROM ai_spend_ledger
		WHERE state = 'settled' ORDER BY id DESC LIMIT 1`).Scan(&settledAt, &settled)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return s, err
	default:
		s.HasReading, s.LastAt, s.LastMicro = true, l.localDay(settledAt.String), settled.Int64
	}

	var above int
	if err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_spend_ledger
		WHERE state = 'settled' AND settled_micro > reserved_micro AND created_at >= ?`, from).Scan(&above); err != nil {
		return s, err
	}
	s.AboveEstimate = above > 0

	conn, err := l.db.Conn(ctx)
	if err != nil {
		return s, err
	}
	defer conn.Close()
	switch err := breaker(ctx, conn, l.clock.Now().UTC()); err {
	case nil:
	case ErrPaused:
		s.Paused = true
	default:
		return s, err
	}
	return s, nil
}

// Corrected reports whether the ledger row already has a correction.
func (l *Ledger) Corrected(ctx context.Context, rowID int64) (bool, error) {
	var n int
	err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ai_spend_corrections WHERE ledger_id = ?`, rowID).Scan(&n)
	return n > 0, err
}

func (l *Ledger) localDay(stored string) string {
	t, err := clock.ParseInstant(stored)
	if err != nil {
		return ""
	}
	return t.In(l.clock.Location()).Format("2006-01-02")
}

// HasPrice reports whether the price table has a row for model.
func HasPrice(model string) bool {
	_, ok := prices[model]
	return ok
}

// IsOpus reports whether model is an Opus model id.
func IsOpus(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "claude-opus")
}
