package services

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
)

// The steps of the six-hour run (GYST-200 c6). They send no message and read
// no mail (answer 282).
const (
	ReconEffectsKind   = "recon.effects"
	ReconTrainingKind  = "recon.training"
	ReconFreshnessKind = "recon.freshness"
	PruneKind          = "jobs.prune"
)

// TrainingSyncer is the part of Service the training step needs.
type TrainingSyncer interface {
	SyncTraining(ctx context.Context) error
}

// RegisterReconcileKinds registers the six-hour kind and its steps on e.
// training may be nil (no Hevy key): that step then does nothing and succeeds.
func RegisterReconcileKinds(e *JobEngine, training TrainingSyncer, loc *time.Location) error {
	kinds := []JobKind{
		{Name: SlotKind, Lane: repository.LaneNormal, Class: repository.ClassInternal, MaxRun: 5 * time.Minute, Tx: slotJob},
		{Name: ReconEffectsKind, Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: 5 * time.Minute,
			Run: func(ctx context.Context, _ *repository.Job) error { _, err := e.ReconcileUnknown(ctx); return err }},
		// The Hevy sync names its integration (K4): once Hevy is switched off the
		// step is not claimed and its open jobs are held.
		{Name: ReconTrainingKind, Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: 5 * time.Minute, Integration: IntegrationHevy,
			Run: func(ctx context.Context, _ *repository.Job) error {
				if training == nil {
					return nil
				}
				err := training.SyncTraining(ctx)
				// The loop that already syncs training may be running, or ran a
				// minute ago: that is not a failure of this step.
				if errors.Is(err, ErrTrainingRunning) || errors.Is(err, ErrTrainingWait) || errors.Is(err, ErrTrainingNotConnected) {
					return nil
				}
				return err
			}},
		{Name: ReconFreshnessKind, Lane: repository.LaneNormal, Class: repository.ClassInternal, MaxRun: 5 * time.Minute,
			Tx: func(ctx context.Context, conn *sql.Conn, j *repository.Job) error {
				return freshnessCheck(ctx, conn, e.now())
			}},
		{Name: PruneKind, Lane: repository.LaneNormal, Class: repository.ClassRead, MaxRun: 5 * time.Minute,
			Run: func(ctx context.Context, _ *repository.Job) error {
				_, _, err := e.repo.PruneJobs(ctx, e.now(), SlotKind)
				if errors.Is(err, repository.ErrClockBehind) {
					return nil // never prune on a clock that is behind the data
				}
				return err
			}},
	}
	for _, k := range kinds {
		if err := e.Register(k); err != nil {
			return err
		}
	}
	return nil
}

// ErrStaleJobs: a job is far past its due time and nobody claimed it.
var ErrStaleJobs = errors.New("jobs are stale")

// freshnessCheck is the stored-data freshness check: no job of this binary's
// lanes may sit ready for more than two slots, and no running job may hold an
// expired lease for that long. It fails (and shows in the list) rather than
// repair anything.
func freshnessCheck(ctx context.Context, conn *sql.Conn, now time.Time) error {
	limit := clock.FormatInstant(now.Add(-12 * time.Hour))
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE (state = 'ready' AND next_at < ?1) OR (state = 'running' AND lease_until < ?1)`, limit).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrStaleJobs
	}
	return nil
}
