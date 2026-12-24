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

// runClockLastTick bounds the tick at shutdown, which runs on a fresh context
// because the loop's own is already cancelled.
const runClockLastTick = 5 * time.Second

func (s *Service) tickRunClock(ctx context.Context) {
	if s.RunClock == nil {
		return
	}
	if err := s.RunClock.Tick(ctx); err != nil && ctx.Err() == nil {
		// Counts only: never a row. Settings is not changed here; the counter
		// standing still shows as a prune that deletes nothing.
		slog.Error("run clock tick failed", "event", "run_clock.tick_failed", "error", err.Error())
	}
}

// RunClockAtStart is the first tick. The app calls it synchronously before the
// first audit prune, so the prune reads a counter this process has touched.
func (s *Service) RunClockAtStart(ctx context.Context) {
	s.tickRunClock(ctx)
}

// RunRunClockLoop ticks every runClockInterval and once more when ctx ends: a
// process that restarts more often than the interval would otherwise never
// count and the prune would never delete.
func (s *Service) RunRunClockLoop(ctx context.Context) {
	ticker := time.NewTicker(runClockInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.Background(), runClockLastTick)
			defer cancel()
			s.tickRunClock(last)
			return
		case <-ticker.C:
			s.tickRunClock(ctx)
		}
	}
}
