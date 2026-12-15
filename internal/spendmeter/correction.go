package spendmeter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"lifeops-tracker/internal/clock"
)

// Reasons Jay can give for a correction: what the Anthropic Console showed.
const (
	ReasonNotBilled    = "console_not_billed"
	ReasonBilledLess   = "console_billed_less"
	AuditActionCorrect = "settings.ai_usage.correct"
)

// ErrCorrectionRefused is returned when a correction is not allowed: the row is
// not a held (unclear, expired or held) row, the amount is above what was held or
// negative, the reason is unknown, or the row already has a correction.
var ErrCorrectionRefused = errors.New("spendmeter: the correction was refused")

// ErrNoActor is returned when a correction arrives without the actor reference,
// ingress or request id its audit record needs. Nothing is written.
var ErrNoActor = errors.New("spendmeter: a correction needs an actor, an ingress and a request id")

// Who is the caller of a correction, as the handler knows it: the same actor
// reference, ingress and request id the other settings audit rows carry.
type Who struct {
	ActorRef  string
	Ingress   string // public, tailnet, internal or job
	RequestID string
}

func (w Who) valid() bool {
	switch w.Ingress {
	case "public", "tailnet", "internal", "job":
	default:
		return false
	}
	return w.ActorRef != "" && w.RequestID != ""
}

// auditInsert writes the audit record of a correction inside its transaction.
// It carries fixed words and numbers only: row id, held, corrected.
type auditInsert func(ctx context.Context, conn *sql.Conn, rowID, held, corrected int64) error

func defaultAudit(l *Ledger, who Who) auditInsert {
	return func(ctx context.Context, conn *sql.Conn, rowID, held, corrected int64) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO audit_events
			(at, actor_type, actor_ref, ingress, action, target_ref, outcome, detail, request_id)
			VALUES (?, 'human', ?, ?, ?, ?, 'success', ?, ?)`,
			clock.FormatInstant(l.clock.Now().UTC()), who.ActorRef, who.Ingress, AuditActionCorrect,
			fmt.Sprintf("ai_spend_ledger:%d", rowID),
			fmt.Sprintf("held=%d corrected=%d", held, corrected), who.RequestID)
		return err
	}
}

// Correct lowers the held amount of one ledger row to corrected micro-USD, as
// Jay read it in the Console. It appends one row to ai_spend_corrections and
// one audit record in a single transaction: if either insert fails neither is
// written. It never updates or deletes a ledger row, and the triggers refuse a
// settled, released or reserved row, an amount above the held one, and a second
// correction. The caller has already checked Jay's password.
func (l *Ledger) Correct(ctx context.Context, rowID, corrected int64, reason string, who Who) error {
	if !who.valid() {
		return ErrNoActor
	}
	return l.correct(ctx, rowID, corrected, reason, defaultAudit(l, who))
}

func (l *Ledger) correct(ctx context.Context, rowID, corrected int64, reason string, audit auditInsert) error {
	// "The Console billed nothing" means exactly 0 (the migration's trigger says so too).
	if corrected < 0 || (reason != ReasonNotBilled && reason != ReasonBilledLess) || (reason == ReasonNotBilled && corrected != 0) {
		return ErrCorrectionRefused
	}
	conn, err := l.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// BEGIN, COMMIT and ROLLBACK run on their own timeout, which the caller's
	// cancel cannot end (plan P4): a cancel must not leave the write lock held
	// or a half-written correction.
	txCtx, cancelTx := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancelTx()
	rollback := rollbackFunc(ctx, conn)
	if _, err := conn.ExecContext(txCtx, "BEGIN IMMEDIATE"); err != nil {
		rollback()
		return err
	}
	committed := false
	defer func() {
		if !committed {
			rollback()
		}
	}()

	// A reservation past its TTL never settled: it holds its worst case and is
	// correctable like an expired row. Expire it here, in the same transaction,
	// so Settings never waits for another AI request to do it (review p5 #4).
	if _, err := conn.ExecContext(ctx,
		`UPDATE ai_spend_ledger SET state = 'expired' WHERE id = ? AND state = 'reserved' AND created_at < ?`,
		rowID, clock.FormatInstant(l.clock.Now().UTC().Add(-reservationTTL))); err != nil {
		return err
	}
	var held int64
	var state string
	err = conn.QueryRowContext(ctx, `SELECT reserved_micro, state FROM ai_spend_ledger WHERE id = ?`, rowID).Scan(&held, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrCorrectionRefused
	}
	if err != nil {
		return err
	}
	if (state != "unclear" && state != "expired" && state != "held") || corrected > held {
		return ErrCorrectionRefused
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO ai_spend_corrections (ledger_id, corrected_micro, reason, corrected_at)
		VALUES (?, ?, ?, ?)`, rowID, corrected, reason, clock.FormatInstant(l.clock.Now().UTC())); err != nil {
		// The triggers' "correction refused" (a second correction, a bad row).
		return ErrCorrectionRefused
	}
	if err := audit(ctx, conn, rowID, held, corrected); err != nil {
		return err
	}
	if _, err := conn.ExecContext(txCtx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}
