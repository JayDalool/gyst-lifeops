package spendmeter

import (
	"context"
	"database/sql"
	"time"

	"lifeops-tracker/internal/clock"
)

// reservationTTL is how long a 'reserved' row may stay open before it counts
// as 'expired'. It still counts at its worst case; expiry only records that
// the settle never arrived (a crash or a failed settle).
const reservationTTL = 10 * time.Minute

// Class is the spending line a call is held to.
type Class string

const (
	// ClassNormal is held to the 20 USD operating target.
	ClassNormal Class = "normal"
	// ClassUrgent is held only to the 30 USD hard cap.
	ClassUrgent Class = "urgent"
)

// countedExpr is one row's share of counted spend: a correction wins, then the
// settled figure, a release counts 0, and anything still open counts its worst case.
const countedExpr = `CASE
	WHEN corrected_micro IS NOT NULL THEN corrected_micro
	WHEN state = 'settled' THEN settled_micro
	WHEN state = 'released' THEN 0
	ELSE reserved_micro END`

// Ledger reads and writes ai_spend_ledger. Every decision that depends on
// counted spend runs inside one BEGIN IMMEDIATE transaction, so two callers
// (goroutines or processes on the same file) cannot both pass the check.
type Ledger struct {
	db    *sql.DB
	clock clock.Clock
}

// NewLedger wraps an open, migrated database.
func NewLedger(db *sql.DB, c clock.Clock) *Ledger {
	return &Ledger{db: db, clock: c}
}

// reservation is what the transport knows before it sends.
type reservation struct {
	agent, task, provider, model string
	class                        Class
	amount                       int64
}

// reserve checks the breaker and the class line and inserts a 'reserved' row,
// all in one write transaction. No network I/O happens here.
func (l *Ledger) reserve(ctx context.Context, r reservation) (int64, error) {
	conn, err := l.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	// A cancel can land after the driver has taken the write lock but before it
	// reports BEGIN as done, so a failed BEGIN is rolled back too. The rollback
	// runs on its own timeout, which the caller's cancel cannot end.
	rollback := func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
		defer cancel()
		conn.ExecContext(rctx, "ROLLBACK")
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		rollback()
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			rollback()
		}
	}()

	now := l.clock.Now().UTC()
	if _, err := conn.ExecContext(ctx,
		`UPDATE ai_spend_ledger SET state = 'expired' WHERE state = 'reserved' AND created_at < ?`,
		clock.FormatInstant(now.Add(-reservationTTL))); err != nil {
		return 0, err
	}

	if err := breaker(ctx, conn, now); err != nil {
		return 0, err
	}

	var counted int64
	if err := conn.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(`+countedExpr+`), 0) FROM ai_spend_ledger WHERE created_at >= ?`,
		clock.FormatInstant(monthStart(l.clock))).Scan(&counted); err != nil {
		return 0, err
	}
	total := counted + r.amount
	switch {
	case total > HardCapMicro:
		return 0, ErrHardCap
	case r.class == ClassNormal && total > OperatingMicro:
		return 0, ErrOperatingLimit
	}

	res, err := conn.ExecContext(ctx, `INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, created_at)
		VALUES (?, ?, ?, ?, ?, 'reserved', ?, ?)`,
		r.agent, r.task, r.provider, r.model, string(r.class), r.amount, clock.FormatInstant(now))
	if err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, err
	}
	committed = true
	return res.LastInsertId()
}

// breakerPause is how long AI stays paused after n unclear rows in a row. The
// ladder is the plan's: 3, 4, 5 and 6 or more rows pause 15 min, 1 h, 6 h, 24 h.
func breakerPause(n int) time.Duration {
	switch {
	case n < 3:
		return 0
	case n == 3:
		return 15 * time.Minute
	case n == 4:
		return time.Hour
	case n == 5:
		return 6 * time.Hour
	}
	return 24 * time.Hour
}

// breakerRows is how many of the newest rows the breaker reads; the ladder
// stops growing at 6, so a few more are enough to find the end of a run.
const breakerRows = 40

// breaker reads the trailing run of unclear rows from the ledger, so the state
// survives a restart and no memory is involved. A run is the newest rows that
// are 'unclear' and not corrected; a settled row, a released row or a corrected
// row ends it. Expired rows (a settle that never arrived) neither extend nor
// end it but do restart the pause, and a fresh 'reserved' row newer than the
// run is the one probe in flight. After each pause exactly one probe may go.
func breaker(ctx context.Context, conn *sql.Conn, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `SELECT state, corrected_micro IS NOT NULL, created_at, COALESCE(settled_at, created_at)
		FROM ai_spend_ledger ORDER BY id DESC LIMIT ?`, breakerRows)
	if err != nil {
		return err
	}
	defer rows.Close()
	run := 0
	probeInFlight := false
	var anchor time.Time
	for rows.Next() {
		var state, created, settled string
		var corrected bool
		if err := rows.Scan(&state, &corrected, &created, &settled); err != nil {
			return err
		}
		switch {
		case state == "reserved":
			if run == 0 {
				probeInFlight = true
			}
			continue
		case state == "expired":
			if t, err := clock.ParseInstant(created); err == nil && t.After(anchor) {
				anchor = t
			}
			continue
		case state == "unclear" && !corrected:
			run++
			if t, err := clock.ParseInstant(settled); err == nil && t.After(anchor) {
				anchor = t
			}
			continue
		}
		break
	}
	if err := rows.Err(); err != nil {
		return err
	}
	pause := breakerPause(run)
	if pause == 0 {
		return nil
	}
	if probeInFlight || now.Before(anchor.Add(pause)) {
		return ErrPaused
	}
	return nil
}

// settle writes the outcome of one reservation. Only an open row ('reserved'
// or 'expired') can change, so a late settle cannot rewrite a corrected row.
func (l *Ledger) settle(ctx context.Context, id int64, state string, settled *int64, inTok, outTok int64) error {
	var amount any
	if settled != nil {
		amount = *settled
	}
	_, err := l.db.ExecContext(ctx, `UPDATE ai_spend_ledger
		SET state = ?, settled_micro = ?, input_tokens = ?, output_tokens = ?, settled_at = ?
		WHERE id = ? AND state IN ('reserved', 'expired')`,
		state, amount, inTok, outTok, clock.FormatInstant(l.clock.Now().UTC()), id)
	return err
}

// ExpireStale marks reservations older than reservationTTL as 'expired'. It
// runs on each reservation and may run at startup; a failure there must never
// stop the app.
func (l *Ledger) ExpireStale(ctx context.Context) error {
	_, err := l.db.ExecContext(ctx,
		`UPDATE ai_spend_ledger SET state = 'expired' WHERE state = 'reserved' AND created_at < ?`,
		clock.FormatInstant(l.clock.Now().UTC().Add(-reservationTTL)))
	return err
}

// Counted returns counted spend for this month and later, in micro-USD.
func (l *Ledger) Counted(ctx context.Context) (int64, error) {
	var counted int64
	err := l.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(`+countedExpr+`), 0) FROM ai_spend_ledger WHERE created_at >= ?`,
		clock.FormatInstant(monthStart(l.clock))).Scan(&counted)
	return counted, err
}

// monthStart is the first instant of the current month in the application
// timezone, in UTC.
func monthStart(c clock.Clock) time.Time {
	now := c.Now().In(c.Location())
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, c.Location()).UTC()
}

// Level is how far counted spend has gone.
type Level int

const (
	LevelNormal Level = iota
	LevelWarning
	LevelOperating
	LevelHardCap
)

// LevelFor maps counted micro-USD to the warning and stop lines.
func LevelFor(counted int64) Level {
	switch {
	case counted >= HardCapMicro:
		return LevelHardCap
	case counted >= OperatingMicro:
		return LevelOperating
	case counted >= WarningMicro:
		return LevelWarning
	}
	return LevelNormal
}
