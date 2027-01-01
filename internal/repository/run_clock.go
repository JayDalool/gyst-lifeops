package repository

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
)

// GYST-202 R0. RunClock counts how long the app has run, so that a wrong wall
// clock alone can never make a row look old enough to delete.

// ErrRunClock means the counter row is missing, doubled, or not an integer.
// Nothing is deleted while it lasts.
var ErrRunClock = errors.New("run clock not usable")

const (
	// RunClockTick is how often the app calls Tick. There is no tick at
	// shutdown (GYST-202 B12), so an app that restarts more often than this never
	// counts, and each restart loses up to one tick: later deletion, never earlier.
	RunClockTick = 5 * time.Minute
	// runClockCap is the most one tick may add; the same number as the
	// run_clock_step trigger, so a suspended host or a stopped process can't
	// push the counter ahead.
	runClockCap = 15 * time.Minute
	// runMarkEvery: one id mark per counted day at most.
	runMarkEvery = 24 * time.Hour
	// runMarkKeep: marks older than this (but the newest of them) are dropped.
	runMarkKeep = 366 * 24 * time.Hour
	// RunClockSlack is how much earlier than the counter proves a row may go
	// when the wall clock agrees: bounds "never over 8 days early".
	RunClockSlack = 7 * 24 * time.Hour
	// RunClockStuckAfter: Settings warns when the counter has not grown for this
	// much of this process's running time (GYST-202 B12). The rule then fails
	// late and silently otherwise.
	RunClockStuckAfter = 24 * time.Hour
)

// runMarkTypes pairs a run_marks type with the table whose newest id it records.
var runMarkTypes = [][2]string{{"audit", "audit_events"}, {"coach_chat", "health_coach_messages"}}

// RunClock is one process's view of the counter in run_clock.
type RunClock struct {
	r    *Repository
	mono func() time.Duration // monotonic, this process only
	mu   sync.Mutex
	base bool          // last is a usable baseline
	last time.Duration // monotonic reading at the last counted tick
	mine string        // nonce this process wrote or saw last

	// What Settings shows (GYST-202 B12). A mutex of its own, so a page never
	// waits for a tick that waits for the write queue.
	smu    sync.Mutex
	sKnown bool          // the last tick read a usable counter
	sSeen  bool          // a tick has read one at all
	sSec   int64         // the counter at the last good tick
	sMoved bool          // this process has seen it grow
	sAt    time.Duration // monotonic reading when it last grew, or first read
}

// RunClockStatus is the counter as this process last read it.
type RunClockStatus struct {
	Known     bool          // false: the last tick could not read or write it
	Seconds   int64         // the counted running time
	Moved     bool          // it has grown since this process started
	SinceMove time.Duration // running time since it last grew (or since the first read)
	Stuck     bool          // SinceMove is RunClockStuckAfter or more
}

// Status reads only memory: no database, no lock that a tick holds.
func (k *RunClock) Status() RunClockStatus {
	if k == nil {
		return RunClockStatus{}
	}
	k.smu.Lock()
	defer k.smu.Unlock()
	if !k.sKnown {
		return RunClockStatus{}
	}
	since := max(k.mono()-k.sAt, 0)
	return RunClockStatus{Known: true, Seconds: k.sSec, Moved: k.sMoved, SinceMove: since, Stuck: since >= RunClockStuckAfter}
}

// note records a tick's result for Status. A value lower than the last one (a
// lost row put back) is not a move.
func (k *RunClock) note(ok bool, sec int64, at time.Duration) {
	k.smu.Lock()
	defer k.smu.Unlock()
	k.sKnown = ok
	if !ok {
		return
	}
	switch {
	case !k.sSeen:
		k.sSeen, k.sSec, k.sAt = true, sec, at
	case sec > k.sSec:
		k.sSec, k.sAt, k.sMoved = sec, at, true
	default:
		k.sSec = sec
	}
}

// NewRunClock takes the monotonic source; nil means clock.Monotonic().
func (r *Repository) NewRunClock(mono func() time.Duration) *RunClock {
	if mono == nil {
		mono = clock.Monotonic()
	}
	return &RunClock{r: r, mono: mono}
}

func readRunClock(ctx context.Context, c *sql.Conn) (sec int64, nonce string, err error) {
	var n int
	var kind string
	err = c.QueryRowContext(ctx, `SELECT count(*), coalesce(max(typeof(seconds)),''), coalesce(max(CASE WHEN typeof(seconds)='integer' THEN seconds END),-1), coalesce(max(nonce),'') FROM run_clock`).Scan(&n, &kind, &sec, &nonce)
	if err != nil {
		return 0, "", err
	}
	if n == 0 {
		return 0, "", sql.ErrNoRows
	}
	if n != 1 || kind != "integer" || sec < 0 {
		return 0, "", ErrRunClock
	}
	return sec, nonce, nil
}

// Tick adds the time since this process's last tick, if no other process wrote
// in between, and records the newest row ids once per counted day.
func (k *RunClock) Tick(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	next := hex.EncodeToString(b)
	var at time.Duration
	var counted int64
	seen := ""
	err := k.r.immediateTx(ctx, func(c *sql.Conn) error {
		// Read while holding the write lock: the intervals of two processes
		// can't overlap (a read before the lock counted 60,000 of 45,000 s).
		at = k.mono()
		sec, nonce, err := readRunClock(ctx, c)
		if errors.Is(err, sql.ErrNoRows) {
			// A lost row comes back no higher than the newest mark.
			if _, err := c.ExecContext(ctx, `INSERT INTO run_clock (id, seconds, nonce) SELECT 1, coalesce(max(seconds),0), ? FROM run_marks`, next); err != nil {
				return err
			}
			seen = next
			if err := c.QueryRowContext(ctx, `SELECT seconds FROM run_clock`).Scan(&sec); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else {
			// Another process wrote since: that time is its own, so only look
			// and let the other one keep counting.
			mine := k.base && nonce == k.mine
			seen = nonce
			if mine {
				add := min(max(at-k.last, 0), runClockCap)
				whole := int64(add / time.Second)
				// Whole seconds; the rest stays in the baseline.
				if add < runClockCap {
					at -= add - time.Duration(whole)*time.Second
				}
				if _, err := c.ExecContext(ctx, `UPDATE run_clock SET seconds = ?, nonce = ? WHERE id = 1`, sec+whole, next); err != nil {
					return err
				}
				sec += whole
				seen = next
			}
		}
		for _, t := range runMarkTypes {
			var top, highest, when int64
			if err := c.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM `+t[1]).Scan(&top); err != nil {
				return err
			}
			if err := c.QueryRowContext(ctx, `SELECT coalesce(max(max_id),0), coalesce(max(seconds),-1) FROM run_marks WHERE type = ?`, t[0]).Scan(&highest, &when); err != nil {
				return err
			}
			if top > highest && (when < 0 || sec-when >= int64(runMarkEvery/time.Second)) {
				if _, err := c.ExecContext(ctx, `INSERT INTO run_marks (type, seconds, max_id) VALUES (?, ?, ?)`, t[0], sec, top); err != nil {
					return err
				}
			}
			// Keep the newest mark older than the keep time, drop those before it.
			if _, err := c.ExecContext(ctx, `DELETE FROM run_marks WHERE type = ?1 AND seconds < (SELECT max(seconds) FROM run_marks WHERE type = ?1 AND seconds <= ?2) AND max_id <= (SELECT max(max_id) FROM run_marks WHERE type = ?1 AND seconds <= ?2)`, t[0], sec-int64(runMarkKeep/time.Second)); err != nil {
				return err
			}
		}
		counted = sec
		return nil
	})
	if err != nil {
		k.base = false // the write may or may not have landed: count nothing until the next baseline
		k.note(false, 0, 0)
		return err
	}
	k.base, k.last, k.mine = true, at, seen
	k.note(true, counted, at)
	return nil
}

// RunBounds gives the highest ids seen for at least period (sure: enough alone)
// and for at least period minus the slack (near: enough together with the wall
// clock), read inside the deleting transaction. A hook so tests that are about
// age alone can hand in their own.
type RunBounds func(ctx context.Context, c *sql.Conn, kind string, period time.Duration) (sure, near int64, err error)

// runBounds is the production RunBounds. No usable counter is an error, so
// nothing is deleted.
func runBounds(ctx context.Context, c *sql.Conn, kind string, period time.Duration) (sure, near int64, err error) {
	sec, _, err := readRunClock(ctx, c)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: %v", ErrRunClock, err)
	}
	q := `SELECT coalesce(max(max_id),0) FROM run_marks WHERE type = ? AND seconds <= ?`
	if err = c.QueryRowContext(ctx, q, kind, sec-int64(period/time.Second)).Scan(&sure); err != nil {
		return 0, 0, err
	}
	err = c.QueryRowContext(ctx, q, kind, sec-int64((period-RunClockSlack)/time.Second)).Scan(&near)
	return sure, near, err
}
