package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-195: the ai_kept migration is numbered below newer migrations that master
// shipped first (20261222100000). Migrate decides by file name in schema_migrations,
// not by "newer than the latest", so a database that already has the newer files
// must still pick it up. This pins that, so nobody "fixes" the runner into
// skipping out-of-order files.
func TestOutOfOrderAIKeptMigrationAppliesOnDatabaseWithNewerOnes(t *testing.T) {
	const late = "20261218100000_meal_item_ai_kept.sql"
	src := filepath.Join("..", "..", "migrations")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	without := t.TempDir()
	for _, e := range entries {
		if e.Name() != late && strings.HasSuffix(e.Name(), ".sql") {
			copyMigration(t, src, without, e.Name())
		}
	}
	database, err := Open(filepath.Join(t.TempDir(), "ooo.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := Migrate(database, without); err != nil {
		t.Fatal(err)
	}
	var newest string
	if err := database.QueryRow(`SELECT MAX(filename) FROM schema_migrations`).Scan(&newest); err != nil {
		t.Fatal(err)
	}
	if newest <= late {
		t.Fatalf("setup: newest applied %s is not newer than %s", newest, late)
	}
	var cols int
	database.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('nutrition_meal_items') WHERE name LIKE 'ai_kept_%'`).Scan(&cols)
	if cols != 0 {
		t.Fatalf("setup: %d ai_kept columns before the migration", cols)
	}
	if err := Migrate(database, src); err != nil {
		t.Fatalf("out-of-order migrate: %v", err)
	}
	database.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('nutrition_meal_items') WHERE name LIKE 'ai_kept_%'`).Scan(&cols)
	if cols != 4 {
		t.Fatalf("ai_kept columns = %d, want 4", cols)
	}
	var applied int
	database.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE filename = ?`, late).Scan(&applied)
	if applied != 1 {
		t.Fatalf("schema_migrations rows for %s = %d, want 1", late, applied)
	}
	if err := Migrate(database, src); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}
