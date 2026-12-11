package repository

import (
	"context"
	"sync"
	"time"
)

// GYST-249: a process-local FIFO in front of BEGIN IMMEDIATE. SQLite hands the
// write lock to whichever busy-waiting connection polls at the right moment,
// so a writer that needs a short critical section can wait behind a stream of
// others for an unbounded time. Admitting writers one at a time, in arrival
// order, bounds the wait of a queued writer by the bodies ahead of it.
//
// The queue covers only immediateTx callers of this process. Plain Exec
// writers, deferred read-first transactions, the migrator and other processes
// still contend through SQLite's own busy timeout (measured in the tests).

const (
	// GYST-207 gap rule: a gapless FIFO starved ordinary writers (25 of 92
	// failed in its probe). After gapAfter of continuous handoffs the next
	// handoff waits gapFor so a plain writer's busy retry can take the lock.
	writeQueueGapAfter = 250 * time.Millisecond
	writeQueueGapFor   = 110 * time.Millisecond
)

type writeWaiter struct {
	ready   chan struct{}
	granted bool
}

type writeQueue struct {
	mu             sync.Mutex
	held           bool
	waiters        []*writeWaiter
	contendedSince time.Time

	// Test seams: a fake clock and timer make the gap rule deterministic.
	now      func() time.Time
	after    func(d time.Duration, f func())
	gapAfter time.Duration
	gapFor   time.Duration
}

func newWriteQueue() *writeQueue {
	return &writeQueue{
		now:      time.Now, //gyst:instant monotonic elapsed time between contended FIFO handoffs
		after:    func(d time.Duration, f func()) { time.AfterFunc(d, f) },
		gapAfter: writeQueueGapAfter,
		gapFor:   writeQueueGapFor,
	}
}

// acquire waits for this caller's turn. A nil return means the caller holds
// the turn and must call release exactly once.
func (q *writeQueue) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	q.mu.Lock()
	if !q.held && len(q.waiters) == 0 {
		q.held = true
		q.mu.Unlock()
		return nil
	}
	w := &writeWaiter{ready: make(chan struct{})}
	q.waiters = append(q.waiters, w)
	q.mu.Unlock()

	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	q.mu.Lock()
	if w.granted {
		// The handoff raced the cancel. Pass the turn on, or it would be lost.
		q.mu.Unlock()
		q.release()
		return ctx.Err()
	}
	for i, other := range q.waiters {
		if other == w {
			q.waiters = append(q.waiters[:i], q.waiters[i+1:]...)
			break
		}
	}
	q.mu.Unlock()
	return ctx.Err()
}

func (q *writeQueue) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiters) == 0 {
		q.held = false
		q.contendedSince = time.Time{}
		return
	}
	now := q.now()
	if q.contendedSince.IsZero() {
		q.contendedSince = now
	} else if now.Sub(q.contendedSince) >= q.gapAfter {
		// The turn stays "held" during the gap so nobody jumps the queue.
		q.after(q.gapFor, func() {
			q.mu.Lock()
			defer q.mu.Unlock()
			q.contendedSince = q.now()
			q.grantLocked()
		})
		return
	}
	q.grantLocked()
}

func (q *writeQueue) grantLocked() {
	if len(q.waiters) == 0 {
		q.held = false
		q.contendedSince = time.Time{}
		return
	}
	w := q.waiters[0]
	q.waiters = q.waiters[1:]
	w.granted = true
	close(w.ready)
}

// length is for tests: how many callers are queued behind the holder.
func (q *writeQueue) length() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.waiters)
}
