package repository

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"lifeops-tracker/internal/db"
)

// GYST-279 c1: two Confirms on one approval at the same moment. The claim is
// the single-use lock (GYST-269), so exactly one may win; the loser must get
// ErrApprovalNotClaimed so its caller never applies or queues a second send.
func TestClaimApprovalTx_DoubleClaimOnlyOneWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claim.db")
	database, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	r := New(database)
	ctx := context.Background()

	var hash = strings.Repeat("ab", 32)
	const now = "2026-12-04T15:00:00.000000000Z"
	tx, err := r.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := r.AddApprovalTx(tx, ApprovalRequest{
		Agent: "secretary", Kind: "test.kind", Origin: "chat", Payload: `{"a":1}`, PayloadHash: hash,
		IdemKey: strings.Repeat("cd", 32), CreatedAt: now, ExpiresAt: "2026-12-05T15:00:00.000000000Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	const racers = 2
	var sends atomic.Int32 // stands in for "a send is queued": only a won claim may reach it
	errs := make([]error, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tx, err := r.BeginTx(ctx)
			if err != nil {
				errs[i] = err
				return
			}
			defer tx.Rollback()
			if err := r.ClaimApprovalTx(tx, id, hash, "secretary", now); err != nil {
				errs[i] = err
				return
			}
			if err := tx.Commit(); err != nil {
				errs[i] = err
				return
			}
			sends.Add(1)
		}(i)
	}
	close(start)
	wg.Wait()

	won, refused := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			won++
		case errors.Is(e, ErrApprovalNotClaimed):
			refused++
		default:
			t.Fatalf("unexpected error from a claim: %v", e)
		}
	}
	if won != 1 || refused != 1 {
		t.Fatalf("want 1 win and 1 refusal, got %d and %d (%v)", won, refused, errs)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("sends queued = %d, want 1", got)
	}
	row, err := r.ApprovalByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != "applied" {
		t.Fatalf("status = %q, want applied", row.Status)
	}
	// A late third claim is refused too.
	tx3, _ := r.BeginTx(ctx)
	defer tx3.Rollback()
	if err := r.ClaimApprovalTx(tx3, id, hash, "secretary", now); !errors.Is(err, ErrApprovalNotClaimed) {
		t.Fatalf("late claim: %v", err)
	}
}
