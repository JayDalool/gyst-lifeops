package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two branches can pick the same timestamp (GYST-181 met GYST-202 R0 at
// 20261226100000). Migrate orders by name, so a shared number is applied in an
// order nobody chose; refuse it at test time.
func TestMigrationNumbersAreUnique(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("..", "..", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		num, _, _ := strings.Cut(e.Name(), "_")
		if prev, dup := seen[num]; dup {
			t.Errorf("migration number %s is used by both %s and %s", num, prev, e.Name())
		}
		seen[num] = e.Name()
	}
}
