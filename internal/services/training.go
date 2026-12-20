package services

import (
	"context"
	"errors"
	"lifeops-tracker/internal/models"
	"log/slog"
	"sync"
	"time"
)

type TrainingProvider interface {
	Fetch(context.Context) ([]models.TrainingEntry, error)
}
type TrainingSync struct {
	Provider    TrainingProvider
	mu          sync.Mutex
	lastAttempt time.Time
}

// Typed forms of the three refusals, so the six-hour job (GYST-200) can tell
// "nothing to do" from a real failure. The texts shown to the user are unchanged.
var (
	ErrTrainingNotConnected = errors.New("hevy not connected")
	ErrTrainingRunning      = errors.New("training sync running")
	ErrTrainingWait         = errors.New("training sync too soon")
)

type typedUserError struct {
	user  error
	typed error
}

func (e typedUserError) Error() string   { return e.user.Error() }
func (e typedUserError) Unwrap() []error { return []error{e.user, e.typed} }

func (s *Service) SyncTraining(ctx context.Context) error {
	if s.Training == nil || s.Training.Provider == nil {
		return typedUserError{userError("Hevy is not connected"), ErrTrainingNotConnected}
	}
	// A revoked Hevy refuses at once, and a revoke cancels a running sync
	// (GYST-201 K2). Tracking comes before the gate read.
	if s.Gate != nil {
		tctx, release, err := s.Gate.Track(ctx, IntegrationHevy)
		if err != nil {
			return userError("Hevy is switched off.")
		}
		defer release()
		ctx = tctx
	}
	t := s.Training
	if !t.mu.TryLock() {
		return typedUserError{userError("A training sync is already running"), ErrTrainingRunning}
	}
	defer t.mu.Unlock()
	if !t.lastAttempt.IsZero() && s.Now().Sub(t.lastAttempt) < time.Minute {
		return typedUserError{userError("Please wait one minute before syncing again"), ErrTrainingWait}
	}
	t.lastAttempt = s.Now()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	entries, err := t.Provider.Fetch(ctx)
	if err != nil {
		// A fetch ended by a revoke is not a provider failure: no failure row.
		if s.Gate != nil && s.Gate.Allowed(ctx, IntegrationHevy) != nil {
			return userError("Hevy is switched off.")
		}
		// The Hevy client returns only fixed, curated text (never the request,
		// the key or the response body), so it is safe to store, log and show.
		_ = s.Repo.TrainingFailure("hevy", err.Error())
		slog.Warn("provider failure", "event", "provider.failed", "provider", "hevy", "error", err.Error())
		return userError(err.Error())
	}
	// A late answer after a revoke saves nothing.
	if s.Gate != nil && s.Gate.Allowed(ctx, IntegrationHevy) != nil {
		return userError("Hevy is switched off.")
	}
	return s.Repo.SaveTraining("hevy", entries, s.Now())
}
func (s *Service) RunTrainingSync(ctx context.Context) {
	if s.Training == nil {
		return
	}
	ticker := time.NewTicker(37 * time.Minute)
	defer ticker.Stop()
	for {
		_ = s.SyncTraining(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
