package repository

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// GYST-322: Cancel and the worker's attempt stamp race on one row. The stamp and
// Cancel are guarded UPDATEs on the same row, so with the same clock reading
// one wins: a Cancel needs send_after > now, the stamp needs send_after <= now,
// and the stamp also closes Cancel for good (attempt_at set).
func TestSendStampAndCancel(t *testing.T) {
	database := migratedDBAt(t, filepath.Join(t.TempDir(), "send.db"))
	t.Cleanup(func() { database.Close() })
	r := New(database)
	ctx := context.Background()
	const (
		created = "2026-12-24T09:00:00.000000000Z"
		confirm = "2026-12-24T09:01:00.000000000Z"
		after   = "2026-12-24T09:01:20.000000000Z"
		start   = "2026-12-24T08:00:00.000000000Z"
	)
	add := func(key string) int64 {
		tx, _ := r.BeginTx(ctx)
		id, err := r.AddApprovalTx(tx, ApprovalRequest{Agent: "secretary", Kind: "test.send", Origin: "chat", Payload: `{"a":1}`,
			PayloadHash: strings.Repeat("ab", 32), IdemKey: strings.Repeat(key, 64), CreatedAt: created, ExpiresAt: "2026-12-24T09:30:00.000000000Z"})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.ClaimApprovalForSendTx(tx, id, strings.Repeat("ab", 32), "secretary", confirm, after, start); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	run := func(f func(*testing.T)) { f(t) }
	run(func(t *testing.T) {
		// Cancel first: the stamp then finds nothing.
		id := add("1")
		tx, _ := r.BeginTx(ctx)
		if ok, _ := r.CancelApprovalSendTx(tx, id, "secretary", "2026-12-24T09:01:10.000000000Z"); !ok {
			t.Fatal("cancel in the hold failed")
		}
		tx.Commit()
		tx, _ = r.BeginTx(ctx)
		if ok, _ := r.StampSendAttemptTx(tx, id, "2026-12-24T09:01:30.000000000Z", start); ok {
			t.Fatal("stamped a cancelled row")
		}
		tx.Rollback()
	})
	run(func(t *testing.T) {
		// Stamp first: a Cancel, even with an early clock reading, finds nothing.
		id := add("2")
		tx, _ := r.BeginTx(ctx)
		if ok, _ := r.StampSendAttemptTx(tx, id, "2026-12-24T09:01:30.000000000Z", start); !ok {
			t.Fatal("stamp after the hold failed")
		}
		tx.Commit()
		tx, _ = r.BeginTx(ctx)
		if ok, _ := r.CancelApprovalSendTx(tx, id, "secretary", "2026-12-24T09:01:10.000000000Z"); ok {
			t.Fatal("cancelled a stamped row")
		}
		tx.Rollback()
	})
	run(func(t *testing.T) {
		// Many stampers on one row: exactly one wins; a row from before the restart never stamps.
		id := add("3")
		var wins atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tx, err := r.BeginTx(ctx)
				if err != nil {
					return
				}
				defer tx.Rollback()
				if ok, err := r.StampSendAttemptTx(tx, id, "2026-12-24T09:01:30.000000000Z", start); err == nil && ok {
					if tx.Commit() == nil {
						wins.Add(1)
					}
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Fatalf("%d stamps won", wins.Load())
		}
		id2 := add("4")
		tx, _ := r.BeginTx(ctx)
		if ok, _ := r.StampSendAttemptTx(tx, id2, "2026-12-24T09:01:30.000000000Z", "2026-12-24T09:01:25.000000000Z"); ok {
			t.Fatal("stamped a row confirmed before the process start")
		}
		tx.Rollback()
	})
}
