package clock

import "time"

// Monotonic returns a reading that only grows while this process runs and does
// not follow the wall clock (GYST-202 R0). It stands still while the host is
// suspended. It lives here because TestNoRawClockOutsideClockPackage allows
// time.Now nowhere else.
func Monotonic() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}
