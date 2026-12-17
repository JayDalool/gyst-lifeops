package spendmeter

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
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
//
// The clock is read once: the expiry cut-off, the breaker, the month and the
// row's created_at all come from that one instant, so a midnight or a clock
// change cannot split a decision across two months (GYST-199 review p8 #2).
// A refusal commits instead of rolling back, so the expiry it just did is kept:
// a stale reservation must not stay invisible behind a refused request
// (review p5 #4).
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
	commit := func() error {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return err
		}
		committed = true
		return nil
	}
	refuse := func(refusal error) (int64, error) {
		if err := commit(); err != nil {
			return 0, err
		}
		return 0, refusal
	}

	now := l.clock.Now().UTC()
	month := appMonth(now, l.clock.Location())
	if _, err := conn.ExecContext(ctx,
		`UPDATE ai_spend_ledger SET state = 'expired' WHERE state = 'reserved' AND created_at < ?`,
		clock.FormatInstant(now.Add(-reservationTTL))); err != nil {
		return 0, err
	}

	if err := breaker(ctx, conn, now, true); err != nil {
		if errors.Is(err, ErrPaused) {
			return refuse(err)
		}
		return 0, err
	}

	var counted int64
	if err := conn.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(`+countedExpr+`), 0) FROM `+countedFrom+` WHERE l.app_month >= ?`,
		month).Scan(&counted); err != nil {
		return 0, err
	}
	// Compare against the room left, never counted + amount, so a huge amount
	// cannot overflow into a pass.
	switch {
	case r.amount < 1:
		return 0, ErrNotRecognised
	case counted >= HardCapMicro:
		return refuse(ErrHardCap)
	case r.amount > HardCapMicro-counted:
		return refuse(ErrHardRoom)
	case r.class == ClassNormal && counted >= OperatingMicro:
		return refuse(ErrOperatingLimit)
	case r.class == ClassNormal && r.amount > OperatingMicro-counted:
		return refuse(ErrOperatingRoom)
	}

	res, err := conn.ExecContext(ctx, `INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES (?, ?, ?, ?, ?, 'reserved', ?, ?, ?, ?, ?)`,
		r.agent, r.task, r.provider, r.model, string(r.class), r.amount, PriceDate, PriceRev, clock.FormatInstant(now), month)
	if err != nil {
		return 0, err
	}
	if err := commit(); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// appMonth is the application-timezone month (YYYY-MM) of an instant.
func appMonth(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01")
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

// breakerRows bounds the rows the breaker reads. Only rows that can matter are
// selected (see breaker), so the bound is applied after the skipped ones are
// gone: 200 released or corrected rows cannot hide an unresolved run, and the
// ladder stops growing at 6, so a bounded read finds it.
const breakerRows = 200

// breaker reads the run of unclear rows from the ledger, so the state survives
// a restart and no memory is involved. The run is every uncorrected row in state
// 'unclear' or 'expired' since the last settled row, newest first; released and
// held rows and corrected rows are not selected at all, so they neither add to
// the run nor end it nor use up the read bound. While the run is 3 or more only
// one reserved row may exist (the probe), and a new probe goes only once the
// pause since the newest run row has passed.
//
// A run row stamped ahead of now (a clock that was set back) must not anchor
// the pause in the future: its stamp becomes now, and with persist true that
// is written once as effective_at, so the origin is bounded and survives a
// restart. Without persist (a read-only caller) the same clamp applies in memory.
func breaker(ctx context.Context, conn *sql.Conn, now time.Time, persist bool) error {
	rows, err := conn.QueryContext(ctx, `SELECT l.id, l.state, l.created_at, l.settled_at, l.effective_at
		FROM `+countedFrom+`
		WHERE l.state IN ('settled', 'reserved') OR (l.state IN ('unclear', 'expired') AND c.id IS NULL)
		ORDER BY l.id DESC LIMIT ?`, breakerRows)
	if err != nil {
		return err
	}
	type future struct{ id int64 }
	var ahead []future
	run := 0
	reserved := false
	var anchor time.Time
scan:
	for rows.Next() {
		var id int64
		var state, created string
		var settled, effective sql.NullString
		if err := rows.Scan(&id, &state, &created, &settled, &effective); err != nil {
			rows.Close()
			return err
		}
		switch state {
		case "settled":
			break scan
		case "reserved":
			reserved = true
		case "unclear", "expired":
			run++
			stamp := created
			if state == "unclear" && settled.Valid {
				stamp = settled.String
			}
			if effective.Valid {
				stamp = effective.String
			}
			t, perr := clock.ParseInstant(stamp)
			if perr != nil {
				continue
			}
			if t.After(now) {
				if !effective.Valid {
					ahead = append(ahead, future{id})
				}
				t = now
			}
			if t.After(anchor) {
				anchor = t
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if persist {
		for _, f := range ahead {
			if _, err := conn.ExecContext(ctx, `UPDATE ai_spend_ledger SET effective_at = ? WHERE id = ? AND effective_at IS NULL`,
				clock.FormatInstant(now), f.id); err != nil {
				return err
			}
		}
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
// set back): no request can still be in flight for it, and its pause origin is
// now, not its future date (effective_at), so three such rows cannot block AI
// for years. A failure there must never stop the app.
func (l *Ledger) ExpireStale(ctx context.Context) error {
	now := l.clock.Now().UTC()
	stamp := clock.FormatInstant(now)
	_, err := l.db.ExecContext(ctx,
		`UPDATE ai_spend_ledger
		 SET state = 'expired', effective_at = CASE WHEN created_at > ? THEN ? ELSE effective_at END
		 WHERE state = 'reserved' AND (created_at < ? OR created_at > ?)`,
		stamp, stamp, clock.FormatInstant(now.Add(-reservationTTL)), stamp)
	return err
}

// Counted returns counted spend for this month and later, in micro-USD. A
// month is the one stored on the row at reservation, so a later zone change or
// a settlement after midnight never moves a row.
func (l *Ledger) Counted(ctx context.Context) (int64, error) {
	var counted int64
	err := l.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(`+countedExpr+`), 0) FROM `+countedFrom+` WHERE l.app_month >= ?`,
		l.currentMonth()).Scan(&counted)
	return counted, err
}

// currentMonth is the application-timezone month of the clock now.
func (l *Ledger) currentMonth() string {
	return appMonth(l.clock.Now().UTC(), l.clock.Location())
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
