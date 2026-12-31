package services

import (
	"context"
	"log/slog"
	"time"

	"lifeops-tracker/internal/repository"
)

// runClockInterval is how often the loop ticks. A variable only so tests can
// shorten it.
var runClockInterval = repository.RunClockTick

func (s *Service) tickRunClock(ctx context.Context) {
	if s.RunClock == nil {
		return
	}
	if err := s.RunClock.Tick(ctx); err != nil && ctx.Err() == nil {
		// Counts only: never a row.
		slog.Error("run clock tick failed", "event", "run_clock.tick_failed", "error", err.Error())
	}
}

// RunClockAtStart is the first tick. The app calls it synchronously before the
// first audit prune, so the prune reads a counter this process has touched.
func (s *Service) RunClockAtStart(ctx context.Context) {
	s.tickRunClock(ctx)
}

// RunRunClockLoop ticks every runClockInterval until ctx ends. There is no tick
// at shutdown (GYST-202 B12): the server has no signal handling, so a stop never
// reaches App.Close. Each restart therefore loses the time since the last tick
// (at most one interval), and a process that restarts more often than every
// interval never counts at all. Both only make deletion later, never earlier.
func (s *Service) RunRunClockLoop(ctx context.Context) {
	ticker := time.NewTicker(runClockInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tickRunClock(ctx)
		}
	}
}
