package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"lifeops-tracker/internal/clock"
)

// Webhook inbox storage (GYST-200 J3, c3). The provider's event id is stored
// only as a hash. The event row and its job are written in ONE immediate
// transaction, so a crash leaves both or neither; job_webhook_events_fixed
// refuses a later UPDATE of job_id, which is why the job is made first and the
// event row carries its id from the INSERT.

var (
	// ErrWebhookBeforeRestore: the event is signed before the last restore, so
	// its key may have been pruned with the lost data and it cannot be told from
	// a replay (N3). The database refuses it too; this is the typed answer.
	ErrWebhookBeforeRestore = errors.New("webhook event is older than the last restore")
)

// WebhookSpec is one event to accept. Job.DedupeKey must derive from
// Source and EventHash; Job.Due must be EventAt, never now.
type WebhookSpec struct {
	Source, EventHash string
	EventAt, Now      time.Time
	Job               JobSpec
}

// AcceptWebhookEvent stores the event and its job once. accepted is false when
// the same (source, hash) was stored before; jobID is then the first job.
func (r *Repository) AcceptWebhookEvent(ctx context.Context, spec WebhookSpec) (jobID int64, accepted bool, err error) {
	err = r.immediateTx(ctx, func(conn *sql.Conn) error {
		var existing sql.NullInt64
		qerr := conn.QueryRowContext(ctx, `SELECT job_id FROM job_webhook_events WHERE source = ? AND event_hash = ?`, spec.Source, spec.EventHash).Scan(&existing)
		if qerr == nil {
			jobID, accepted = existing.Int64, false
			return nil
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		var restored sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT restored_at FROM job_state WHERE id = 1`).Scan(&restored); err != nil {
			return err
		}
		if restored.Valid && clock.FormatInstant(spec.EventAt) < restored.String {
			return ErrWebhookBeforeRestore
		}
		id, _, err := EnqueueJobTx(ctx, conn, spec.Job)
		if err != nil {
			return err
		}
		r.hook("in_webhook_tx_job")
		if _, err := conn.ExecContext(ctx, `INSERT INTO job_webhook_events (source, event_hash, event_at, received_at, job_id) VALUES (?, ?, ?, ?, ?)`,
			spec.Source, spec.EventHash, clock.FormatInstant(spec.EventAt), clock.FormatInstant(spec.Now), id); err != nil {
			return err
		}
		r.hook("in_webhook_tx")
		jobID, accepted = id, true
		return nil
	})
	if err == nil {
		r.hook("after_webhook_commit")
	}
	return jobID, accepted, err
}

// PruneWebhookEvents deletes events received before cutoff (webhook ids are kept
// 30 days). A key is never freed while a producer can still make it again:
// the caller passes a cutoff older than the provider's replay window.
func (r *Repository) PruneWebhookEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := r.immediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `DELETE FROM job_webhook_events WHERE received_at < ?`, clock.FormatInstant(cutoff))
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}
