package repository

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// GYST-369 L6: DeleteAuditEventsBefore deletes by date alone, so it must never run
// in production; only the counted-time prune (PruneAuditBatches) may delete audit rows.
func TestDeleteAuditEventsBeforeHasNoProductionCaller(t *testing.T) {
	root := filepath.Join("..", "..")
	var hits []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == ".claude" || n == "node_modules" || n == "artifacts" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, "DeleteAuditEventsBefore") && !strings.HasPrefix(strings.TrimSpace(line), "//") && !strings.Contains(line, "func (r *Repository) DeleteAuditEventsBefore") {
				hits = append(hits, p+": "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 0 {
		t.Fatalf("non-test code uses DeleteAuditEventsBefore: %v", hits)
	}
}

// GYST-369 L5: InsertAuditEvent waits in the write queue, so a held queue makes
// it give up at the admission deadline with ErrWriteQueueTimeout and store nothing.
func TestInsertAuditEventQueueTimeoutWritesNothing(t *testing.T) {
	old := immediateTxAdmissionTimeout
	immediateTxAdmissionTimeout = 150 * time.Millisecond
	defer func() { immediateTxAdmissionTimeout = old }()
	r := testRepository(t)
	ctx := context.Background()
	started, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- r.immediateTx(ctx, func(*sql.Conn) error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started
	start := time.Now()
	err := r.InsertAuditEvent(ctx, AuditEvent{At: atDay(0), ActorType: "human", ActorRef: "queued-out", Ingress: "public", Action: "login.failed", Outcome: "denied"})
	took := time.Since(start)
	close(release)
	if herr := <-holder; herr != nil {
		t.Fatal(herr)
	}
	if !errors.Is(err, ErrWriteQueueTimeout) {
		t.Fatalf("got %v, want ErrWriteQueueTimeout", err)
	}
	if took > 2*time.Second {
		t.Fatalf("gave up after %v, the deadline is 150 ms", took)
	}
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM audit_events WHERE actor_ref = 'queued-out'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d rows written after the timeout", n)
	}
}
