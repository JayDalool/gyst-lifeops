package repository

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
