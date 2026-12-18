package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"lifeops-tracker/internal/panicsafe"
)

// GYST-218: one written rule for a panic in a background loop. Before, it ended the whole process and the
// runtime printed the panic value and stack to stderr. Now each run is guarded: a panic logs one line (the
// loop name, the panic's type and its code place, never the value) and the loop starts again after a delay
// that starts at loopMinDelay and doubles with each panic up to loopMaxDelay. A run that worked at least as
// long as the delay it waited counts as healthy and puts the delay back to loopMinDelay, so a once-a-day
// panic does not wait an hour. A loop that returns on its own before shutdown is logged once and not restarted.
// No loop stops silently: it either restarts, or says it ended.
const (
	loopMinDelay = time.Minute
	loopMaxDelay = time.Hour
)

// loopClock is injected by the tests; production uses the wall clock and a timer.
type loopClock struct {
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) // returns when d has passed or ctx is done
}

var wallLoopClock = loopClock{
	now: time.Now, //gyst:instant run length for the restart delay, not a calendar day
	sleep: func(ctx context.Context, d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
		}
	},
}

// startLoop runs one background loop under runLoop and counts it in wg, which App.Close waits for.
func startLoop(ctx context.Context, wg *sync.WaitGroup, logger *slog.Logger, name string, run func(context.Context)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		runLoop(ctx, logger, name, run, wallLoopClock)
	}()
}

func runLoop(ctx context.Context, logger *slog.Logger, name string, run func(context.Context), clk loopClock) {
	delay, waited := loopMinDelay, loopMinDelay
	for {
		start := clk.now()
		panicked, typ, at := guardedRun(ctx, run)
		if !panicked {
			if ctx.Err() == nil {
				logger.LogAttrs(ctx, slog.LevelInfo, "background loop ended", slog.String("loop", name))
			}
			return
		}
		logger.LogAttrs(ctx, slog.LevelError, "background loop panicked",
			slog.String("loop", name), slog.String("panic_type", typ), slog.String("panic_at", at))
		if clk.now().Sub(start) >= waited {
			delay = loopMinDelay
		}
		clk.sleep(ctx, delay)
		if ctx.Err() != nil {
			return
		}
		waited = delay
		delay = min(delay*2, loopMaxDelay)
	}
}

// guardedRun calls run once and reports a panic as its type and code place only.
func guardedRun(ctx context.Context, run func(context.Context)) (panicked bool, typ, at string) {
	defer func() {
		if v := recover(); v != nil {
			panicked = true
			typ, at = panicsafe.Describe(v)
		}
	}()
	run(ctx)
	return false, "", ""
}
