package secretary

import (
	"time"

	"lifeops-tracker/internal/healthcoach"
)

// SetAfterEnterWait installs a hook that runs in EnsureFresh after a caller has
// registered as waiting and before it starts waiting, so a test can pause a
// caller at that point without racing on sleeps (GYST-164).
func SetAfterEnterWait(f *Freshener, fn func()) { f.afterEnter = fn }

// SetWallClock replaces the wait budget's clock so a test can see where it is
// read (GYST-170).
func SetWallClock(f *Freshener, fn func() time.Time) { f.wall = fn }

// LockHeld reports whether f.mu is held by someone right now (GYST-170).
func LockHeld(f *Freshener) bool {
	if f.mu.TryLock() {
		f.mu.Unlock()
		return false
	}
	return true
}

// GuardKinds names every kind a text hits (guard.go).
func GuardKinds(text string) []string { return guardKinds(text, false) }

// Entropy is the Shannon entropy in bits per character that the api_token rule uses.
func Entropy(s string) float64 { return shannon(s) }

// GateTool wraps a test-only tool the way Catalogue.Tools wraps every tool, so a
// test can run the gate over a result the filters do not know.
func (c *Catalogue) GateTool(t healthcoach.Tool) healthcoach.Tool { return c.gate(t) }

// ResetGuardCounters forgets the guard's day and its count, so a test starts
// from none.
func ResetGuardCounters() {
	skips.mu.Lock()
	defer skips.mu.Unlock()
	skips.day, skips.n = "", 0
}
