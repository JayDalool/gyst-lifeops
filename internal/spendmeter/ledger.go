package spendmeter

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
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

// countedExpr is one row's share of counted spend: a correction (its own row in
// ai_spend_corrections) wins, then the settled figure, a release counts 0, and
// anything still open counts its worst case. Use it with countedFrom.
const countedExpr = `CASE
	WHEN c.corrected_micro IS NOT NULL THEN c.corrected_micro
	WHEN l.state = 'settled' THEN l.settled_micro
	WHEN l.state = 'released' THEN 0
	ELSE l.reserved_micro END`

// countedFrom joins each ledger row to its correction, if any.
const countedFrom = `ai_spend_ledger l LEFT JOIN ai_spend_corrections c ON c.ledger_id = l.id`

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

	rollback := rollbackFunc(ctx, conn)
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
		`SELECT COALESCE(SUM(`+countedExpr+`), 0) FROM `+countedFrom+` WHERE l.created_at >= ?`,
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
		(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at)
		VALUES (?, ?, ?, ?, ?, 'reserved', ?, ?, ?, ?)`,
		r.agent, r.task, r.provider, r.model, string(r.class), r.amount, PriceDate, PriceRev, clock.FormatInstant(now))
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
// stops growing at 6, so a bounded read is enough to find the run.
const breakerRows = 200

// breaker reads the run of unclear rows from the ledger, so the state survives
// a restart and no memory is involved. The run is every uncorrected row in state
// 'unclear' or 'expired' since the last settled row, newest first; released rows
// neither add to it nor end it, and a corrected row no longer counts. While the
// run is 3 or more only one reserved row may exist (the probe), and a new
// probe goes only once the pause since the newest run row has passed.
func breaker(ctx context.Context, conn *sql.Conn, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `SELECT l.state, c.id IS NOT NULL, l.created_at, COALESCE(l.settled_at, l.created_at)
		FROM `+countedFrom+` ORDER BY l.id DESC LIMIT ?`, breakerRows)
	if err != nil {
		return err
	}
	defer rows.Close()
	run := 0
	reserved := false
	var anchor time.Time
scan:
	for rows.Next() {
		var state, created, settled string
		var corrected bool
		if err := rows.Scan(&state, &corrected, &created, &settled); err != nil {
			return err
		}
		switch state {
		case "settled":
			break scan
		case "reserved":
			reserved = true
		case "unclear", "expired":
			if corrected {
				continue
			}
			run++
			stamp := settled
			if state == "expired" {
				stamp = created
			}
			if t, err := clock.ParseInstant(stamp); err == nil && t.After(anchor) {
				anchor = t
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	pause := breakerPause(run)
	if pause == 0 {
		return nil
	}
	if reserved || now.Before(anchor.Add(pause)) {
		return ErrPaused
	}
	return nil
}

// settle writes the outcome of one reservation. Only an open row ('reserved'
// or 'expired') can change, so a late settle cannot rewrite a corrected row.
//
// tokens is nil when the reply gave no usable usage: the columns are then NULL,
// not 0. A release applies to a 'reserved' row only (the migration says so too).
func (l *Ledger) settle(ctx context.Context, id int64, state string, settled *int64, tokens *tokenCount) error {
	var amount, inTok, outTok, cw, cr, served any
	if settled != nil {
		amount = *settled
	}
	if tokens != nil {
		inTok, outTok, served = tokens.in, tokens.out, tokens.served
		// Cache counts are stored only when the reply reported some, so a
		// reply without them stays NULL, not 0.
		if tokens.cacheWrite > 0 {
			cw = tokens.cacheWrite
		}
		if tokens.cacheRead > 0 {
			cr = tokens.cacheRead
		}
	}
	open := `('reserved', 'expired')`
	if state == "released" {
		open = `('reserved')`
	}
	_, err := l.db.ExecContext(ctx, `UPDATE ai_spend_ledger
		SET state = ?, settled_micro = ?, input_tokens = ?, output_tokens = ?,
		    cache_creation_tokens = ?, cache_read_tokens = ?, served_model = ?, settled_at = ?
		WHERE id = ? AND state IN `+open,
		state, amount, inTok, outTok, cw, cr, served, clock.FormatInstant(l.clock.Now().UTC()), id)
	return err
}

// tokenCount is the input and output tokens of a reply that had usage.
type tokenCount struct {
	in, out, cacheWrite, cacheRead int64
	served                         string
}

// ExpireStale marks reservations older than reservationTTL as 'expired'. At
// startup it also expires a reservation dated ahead of now (a clock that was
// set back): no request can still be in flight for it. A failure there must
// never stop the app.
func (l *Ledger) ExpireStale(ctx context.Context) error {
	now := l.clock.Now().UTC()
	_, err := l.db.ExecContext(ctx,
		`UPDATE ai_spend_ledger SET state = 'expired' WHERE state = 'reserved' AND (created_at < ? OR created_at > ?)`,
		clock.FormatInstant(now.Add(-reservationTTL)), clock.FormatInstant(now))
	return err
}

// Counted returns counted spend for this month and later, in micro-USD.
func (l *Ledger) Counted(ctx context.Context) (int64, error) {
	var counted int64
	err := l.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(`+countedExpr+`), 0) FROM `+countedFrom+` WHERE l.created_at >= ?`,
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

// rollbackFunc returns the rollback for a transaction on conn. A cancel can land
// after the driver has taken the write lock but before it reports BEGIN as done,
// so a failed BEGIN is rolled back too. The rollback runs on its own timeout,
// which the caller's cancel cannot end. A rollback that fails for any reason but
// "no transaction is active" leaves the connection in an unknown state: it is
// dropped from the pool (driver.ErrBadConn), as repository.immediateTx does.
func rollbackFunc(ctx context.Context, conn *sql.Conn) func() {
	return func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
		defer cancel()
		if _, err := conn.ExecContext(rctx, "ROLLBACK"); err != nil && !strings.Contains(err.Error(), "no transaction is active") {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}
}
