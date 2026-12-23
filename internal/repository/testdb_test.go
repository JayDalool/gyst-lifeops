package repository

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
)

// Under -race, replaying every migration for every test dominated this
// package's run time and put it close to go test's 10-minute limit on the CI
// VM (GYST-275). So the migrations run once per test binary into a template,
// and every test gets its own copy of the template's bytes: the same schema
// and seed rows, and still one independent database file per test. This
// mirrors internal/handlers/testdb_test.go. One difference from migrating per
// test: the seed rows' random uuid values and generated timestamps are the
// same in every copy within one run (still new on every run).
//
// Two guards keep the shortcut honest:
//   - Nothing re-migrates a copy. Each copy must already record every
//     migration file in schema_migrations, so an empty or partly migrated
//     template fails every test instead of quietly costing a full migration
//     per test again.
//   - The template file exists only while it is built, in the first caller's
//     t.TempDir(). The directory is deleted once the bytes are in memory,
//     also when the build fails or panics. Only this file may call db.Migrate.
//
// Test processes started from a test binary (the kill-point child) never
// build a template: they open the database file their parent prepared.

var testDBTemplate struct {
	once       sync.Once
	data       []byte
	sum        [sha256.Size]byte
	migrations []string // the migration files it holds, sorted
	left       error    // why its build directory couldn't be deleted, if so
	err        error
}

func testMigrationsDir() string { return filepath.Join("..", "..", "migrations") }

// migratedTemplate builds the template on first use, in t's temporary
// directory, and returns its bytes and migration files.
func migratedTemplate(t *testing.T) ([]byte, []string, error) {
	testDBTemplate.once.Do(func() {
		// Set first, so a build cut short by Fatal or a panic can't leave a
		// template that looks finished.
		testDBTemplate.err = errors.New("the template build did not finish")
		data, migrations, left, err := templateFrom(t.TempDir(), testMigrationsDir())
		testDBTemplate.data, testDBTemplate.migrations, testDBTemplate.left, testDBTemplate.err = data, migrations, left, err
		testDBTemplate.sum = sha256.Sum256(data)
	})
	return testDBTemplate.data, testDBTemplate.migrations, testDBTemplate.err
}

// templateFrom migrates a new database in dir, returns the file's bytes and
// the migration files it applied, and deletes dir on every path, a panic
// included. left is the error if dir was still there after
// removeTemplateDir's retries; the bytes are good either way.
func templateFrom(dir, migrationsDir string) (data []byte, migrations []string, left, err error) {
	defer func() { left = removeTemplateDir(dir) }()
	migrations, err = migrationFiles(migrationsDir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list the migrations: %w", err)
	}
	path := filepath.Join(dir, "template.db")
	database, err := db.Open(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open the template db: %w", err)
	}
	// Runs before the deletion above, on every path. Closing twice is harmless.
	defer database.Close()
	if err := db.Migrate(database, migrationsDir); err != nil {
		return nil, nil, nil, fmt.Errorf("migrate the template db: %w", err)
	}
	// Fold the WAL into the main file, which alone is read below.
	var busy, walPages, checkpointed int
	if err := database.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &walPages, &checkpointed); err != nil {
		return nil, nil, nil, fmt.Errorf("checkpoint the template db: %w", err)
	}
	if busy != 0 {
		return nil, nil, nil, errors.New("checkpoint the template db: SQLite reported busy")
	}
	if err := database.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("close the template db: %w", err)
	}
	// Closing the last connection deletes the WAL. A WAL with content left
	// behind could hold commits the main file lacks.
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
		return nil, nil, nil, fmt.Errorf("the template db's WAL still holds %d bytes after closing", info.Size())
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, fmt.Errorf("check the template db's WAL: %w", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read the template db: %w", err)
	}
	return data, migrations, nil, nil
}

// removeTemplateDir deletes dir, retrying for up to two seconds, and returns
// the last error if dir is still there.
func removeTemplateDir(dir string) error {
	deadline := time.Now().Add(2 * time.Second)
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.RemoveAll(dir)
		if err == nil || !time.Now().Before(deadline) {
			return err
		}
		time.Sleep(min(wait, time.Until(deadline)))
	}
}

// migrationFiles lists the migrations the way db.Migrate selects them: the
// .sql files in dir, sorted by name.
func migrationFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			files = append(files, entry.Name())
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no .sql files in %s", dir)
	}
	sort.Strings(files)
	return files, nil
}

// migratedDBAt writes a copy of the migrated template to path, opens it and
// returns it. The caller owns the handle and closes it as before; path stays
// the caller's own, so tests that reopen the file or hand it to another
// process keep working.
func migratedDBAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	data, migrations, err := migratedTemplate(t)
	if err != nil {
		t.Fatalf("build the template db: %v", err)
	}
	database, err := openTemplateCopy(path, data, migrations)
	if err != nil {
		t.Fatalf("copy the template db: %v", err)
	}
	return database
}

// rerunMigrate runs Migrate again on an already migrated database, as a
// restarting binary does. It must be a no-op; the caller checks nothing was
// rewritten. It lives here because only this file may call db.Migrate.
func rerunMigrate(t *testing.T, database *sql.DB, migrationsDir string) {
	t.Helper()
	if err := db.Migrate(database, migrationsDir); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

// openTemplateCopy writes a template's bytes to path, opens it and checks it
// holds every migration. db.Migrate isn't run on the copy: on a template
// missing migrations it would quietly apply them in every test, hiding the
// fault.
func openTemplateCopy(path string, data []byte, migrations []string) (*sql.DB, error) {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, err
	}
	database, err := db.Open(path)
	if err != nil {
		return nil, err
	}
	if err := checkFullyMigrated(database, migrations); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// checkFullyMigrated requires schema_migrations to record exactly the given
// migration files.
func checkFullyMigrated(database *sql.DB, migrations []string) error {
	rows, err := database.Query(`SELECT filename FROM schema_migrations ORDER BY filename`)
	if err != nil {
		return fmt.Errorf("not a migrated database: %w", err)
	}
	defer rows.Close()
	var applied []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		applied = append(applied, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if slices.Equal(applied, migrations) {
		return nil
	}
	var missing, unexpected []string
	for _, name := range migrations {
		if !slices.Contains(applied, name) {
			missing = append(missing, name)
		}
	}
	for _, name := range applied {
		if !slices.Contains(migrations, name) {
			unexpected = append(unexpected, name)
		}
	}
	return fmt.Errorf("not fully migrated: schema_migrations has %d of %d migrations; missing %q, unexpected %q",
		len(applied)-len(unexpected), len(migrations), missing, unexpected)
}

// copyMigrations copies the first n migration files into a new directory and
// returns it.
func copyMigrations(t *testing.T, n int) string {
	t.Helper()
	files, err := migrationFiles(testMigrationsDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range files[:n] {
		body, err := os.ReadFile(filepath.Join(testMigrationsDir(), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func hasProbe(t *testing.T, database *sql.DB) bool {
	t.Helper()
	var n int
	if err := database.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'zz_isolation_probe'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// A copy records every migration file in schema_migrations.
func TestTemplateCopyIsFullyMigrated(t *testing.T) {
	database := migratedDBAt(t, filepath.Join(t.TempDir(), "lifeops.db"))
	defer database.Close()
	files, err := migrationFiles(testMigrationsDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 2 {
		t.Fatalf("only %d migrations; want the full set", len(files))
	}
	if err := checkFullyMigrated(database, files); err != nil {
		t.Fatal(err)
	}
}

// Copies are independent: a write to one database is invisible to another
// copy and to every later copy, and the template's bytes never change. The
// positive control shows the check would see a shared file.
func TestTemplateCopiesAreIndependent(t *testing.T) {
	pathA := filepath.Join(t.TempDir(), "lifeops.db")
	pathB := filepath.Join(t.TempDir(), "lifeops.db")
	a := migratedDBAt(t, pathA)
	defer a.Close()
	b := migratedDBAt(t, pathB)
	defer b.Close()
	if _, err := a.Exec(`CREATE TABLE zz_isolation_probe (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(`INSERT INTO zz_isolation_probe VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	again, err := db.Open(pathA)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if !hasProbe(t, again) {
		t.Fatal("positive control: a second handle on the same file must see the write")
	}
	if hasProbe(t, b) {
		t.Fatal("a write to one test's database reached another test's database")
	}
	later := migratedDBAt(t, filepath.Join(t.TempDir(), "lifeops.db"))
	defer later.Close()
	if hasProbe(t, later) {
		t.Fatal("a write to one test's database reached the template")
	}
	if sha256.Sum256(testDBTemplate.data) != testDBTemplate.sum {
		t.Fatal("the template bytes changed")
	}
}

// A copy must already hold every migration: an empty or partly migrated
// template is refused, with the missing migration named, instead of being
// migrated again. The real template is the positive control.
func TestTemplateRejectsIncompleteTemplate(t *testing.T) {
	data, migrations, err := migratedTemplate(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 2 {
		t.Fatalf("only %d migrations; want enough to leave one out", len(migrations))
	}
	t.Run("complete template accepted", func(t *testing.T) {
		database, err := openTemplateCopy(filepath.Join(t.TempDir(), "lifeops.db"), data, migrations)
		if err != nil {
			t.Fatalf("the real template was refused: %v", err)
		}
		database.Close()
	})
	t.Run("empty template refused", func(t *testing.T) {
		database, err := openTemplateCopy(filepath.Join(t.TempDir(), "lifeops.db"), nil, migrations)
		if err == nil {
			database.Close()
			t.Fatal("an empty template was accepted")
		}
		if !strings.Contains(err.Error(), "schema_migrations") {
			t.Fatalf("the error doesn't say the copy isn't migrated: %v", err)
		}
	})
	t.Run("partly migrated template refused", func(t *testing.T) {
		newest := migrations[len(migrations)-1]
		partial, applied, _, err := templateFrom(t.TempDir(), copyMigrations(t, len(migrations)-1))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(applied, newest) || len(applied) != len(migrations)-1 {
			t.Fatalf("the partial template applied %q; want all but %s", applied, newest)
		}
		database, err := openTemplateCopy(filepath.Join(t.TempDir(), "lifeops.db"), partial, migrations)
		if err == nil {
			database.Close()
			t.Fatalf("a template without %s was accepted", newest)
		}
		if !strings.Contains(err.Error(), newest) {
			t.Fatalf("the error doesn't name the missing migration %s: %v", newest, err)
		}
	})
}

// The template exists on disk only while it is built: its directory is gone
// once the bytes are read, and also when the build fails, so a test binary
// killed later leaves no template behind.
func TestTemplateIsDeletedOnceRead(t *testing.T) {
	t.Run("shared template", func(t *testing.T) {
		if _, _, err := migratedTemplate(t); err != nil {
			t.Fatal(err)
		}
		if testDBTemplate.left != nil {
			t.Fatalf("the shared template's build directory wasn't deleted: %v", testDBTemplate.left)
		}
	})
	t.Run("after a build", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("positive control: the build directory must exist first: %v", err)
		}
		// One migration is enough to build a database file.
		data, _, left, err := templateFrom(dir, copyMigrations(t, 1))
		if err != nil {
			t.Fatal(err)
		}
		if len(data) == 0 {
			t.Fatal("the template has no bytes")
		}
		requireDeleted(t, dir, left)
	})
	t.Run("after a failed build", func(t *testing.T) {
		dir := t.TempDir()
		migrations := copyMigrations(t, 1)
		if err := os.WriteFile(filepath.Join(migrations, "99999999999999_broken.sql"), []byte("NOT SQL;"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, left, err := templateFrom(dir, migrations)
		if err == nil || !strings.Contains(err.Error(), "migrate the template db") {
			t.Fatalf("a broken migration went unreported: %v", err)
		}
		requireDeleted(t, dir, left)
	})
}

func requireDeleted(t *testing.T, dir string, left error) {
	t.Helper()
	if left != nil {
		t.Fatalf("the build directory %s wasn't deleted: %v", dir, left)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the build directory %s is still there (stat: %v)", dir, err)
	}
}
