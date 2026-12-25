package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const syncMigrations = "../../migrations_sync"

func syncPath(t *testing.T) string { return filepath.Join(t.TempDir(), "data", "sync.db") }

func mustSyncOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	d, err := OpenSync(path, syncMigrations)
	if err != nil {
		t.Fatalf("OpenSync: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func brokenFiles(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		if strings.Contains(e.Name(), ".broken-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// sync.db is its own file with its own schema_migrations, made 0600 (side files
// too), and holds only the calendar tables and the mail count (GYST-308).
func TestSyncDBIsSeparateAndPrivate(t *testing.T) {
	path := syncPath(t)
	d := mustSyncOpen(t, path)
	if _, err := d.Exec(`INSERT INTO calendar_sync (integration, account_ref, synced_at) VALUES ('google_calendar', 'ref', '2026-12-22T10:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"", "-wal", "-shm"} {
		fi, err := os.Stat(path + f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("sync.db%s mode %v", f, fi.Mode().Perm())
		}
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM schema_migrations WHERE filename = '20261223100000_calendar_events.sql'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("own schema_migrations: %d, %v", n, err)
	}
	rows, err := d.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		names = append(names, s)
	}
	if got := strings.Join(names, ","); got != "calendar_events,calendar_sync,mail_ai_switch,mail_headers,mail_sync,schema_migrations" {
		t.Errorf("tables %s", got)
	}
}

// A file that fails open, one that fails quick_check and one whose migrate fails
// are each moved aside (with -wal and -shm, never deleted), a fresh file is made
// and the open succeeds.
func TestBrokenSyncDBIsMovedAside(t *testing.T) {
	t.Run("does not open", func(t *testing.T) {
		path := syncPath(t)
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte("this is not a database, just text padded out to be longer than a sqlite header "+strings.Repeat("x", 200)), 0o600)
		d := mustSyncOpen(t, path)
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM calendar_events`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("fresh file: %d, %v", n, err)
		}
		moved := brokenFiles(t, filepath.Dir(path))
		if len(moved) != 1 {
			t.Fatalf("moved aside: %v", moved)
		}
		for _, m := range moved {
			if !strings.Contains(m, ".db") {
				t.Errorf("%s no longer ends in a .db name the permission scan lists", m)
			}
		}
	})
	t.Run("fails quick_check", func(t *testing.T) {
		path := syncPath(t)
		d, err := OpenSync(path, syncMigrations)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 400; i++ {
			if _, err := d.Exec(`INSERT INTO calendar_events VALUES ('google_calendar', 'ref', ?, '2026-12-22T10:00:00.000000000Z', '2026-12-22T11:00:00.000000000Z', 0, 1, ?)`,
				"id"+strings.Repeat("0", 6)+string(rune('a'+i%26))+string(rune('a'+i/26)), strings.Repeat("t", 300)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := d.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			t.Fatal(err)
		}
		d.Close()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for i := 3 * 4096; i < len(b) && i < 5*4096; i++ { // overwrite two table pages
			b[i] = 0xAB
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		d2 := mustSyncOpen(t, path)
		var n int
		if err := d2.QueryRow(`SELECT count(*) FROM calendar_events`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("fresh file: %d, %v", n, err)
		}
		if moved := brokenFiles(t, filepath.Dir(path)); len(moved) == 0 {
			t.Fatal("the damaged file was not moved aside")
		}
	})
	t.Run("fails migrate", func(t *testing.T) {
		path := syncPath(t)
		os.MkdirAll(filepath.Dir(path), 0o755)
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		// A table of the same name without a schema_migrations record: the
		// migration's CREATE TABLE cannot apply.
		if _, err := raw.Exec(`CREATE TABLE calendar_events (x TEXT)`); err != nil {
			t.Fatal(err)
		}
		raw.Close()
		d := mustSyncOpen(t, path)
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM calendar_events`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("fresh file: %d, %v", n, err)
		}
		if moved := brokenFiles(t, filepath.Dir(path)); len(moved) == 0 {
			t.Fatal("the file whose migrate failed was not moved aside")
		}
	})
	t.Run("second failure is an error, not a panic", func(t *testing.T) {
		path := syncPath(t)
		if _, err := OpenSync(path, filepath.Join(t.TempDir(), "no-such-migrations")); err == nil {
			t.Fatal("a missing migrations folder opened a database")
		}
	})
}

// The side files go with the main file, renamed and not deleted, under names that
// still end in .db, .db-wal and .db-shm (the permission scan matches those).
func TestMoveSyncAsideTakesTheSideFiles(t *testing.T) {
	path := syncPath(t)
	os.MkdirAll(filepath.Dir(path), 0o755)
	for _, f := range []string{"", "-wal", "-shm"} {
		if err := os.WriteFile(path+f, []byte("content"+f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := moveSyncAside(path, time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(path + f); !os.IsNotExist(err) {
			t.Errorf("sync.db%s is still in place", f)
		}
		b, err := os.ReadFile(filepath.Join(filepath.Dir(path), "sync.broken-20261222T100000Z.db"+f))
		if err != nil || string(b) != "content"+f {
			t.Errorf("moved sync.db%s: %q, %v", f, b, err)
		}
	}
}

// GYST-308: a sync.db made by GYST-270 (calendar tables only) gains the mail count
// table on the next open and keeps its rows; a fresh file gets both; the CHECKs
// refuse a count outside 0..1000 and a "more" flag that is not 0 or 1.
func TestMailSyncTableMigratesFreshAndFromTheCalendarEra(t *testing.T) {
	// A GYST-270-era file: only the first migration applied.
	era := t.TempDir()
	first, err := os.ReadFile(filepath.Join(syncMigrations, "20261223100000_calendar_events.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(era, "20261223100000_calendar_events.sql"), first, 0o600); err != nil {
		t.Fatal(err)
	}
	path := syncPath(t)
	d, err := OpenSync(path, era)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO calendar_sync (integration, account_ref, synced_at) VALUES ('google_calendar', 'ref', '2026-12-22T10:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if d, err = OpenSync(path, syncMigrations); err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM calendar_sync`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("calendar row after the upgrade: %d %v", n, err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM schema_migrations WHERE filename = '20261224100000_mail_messages.sql'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("mail migration not recorded: %d %v", n, err)
	}
	if _, err := d.Exec(`INSERT INTO mail_sync VALUES ('zoho_mail', 'ref', '2026-12-22T10:00:00.000000000Z', 1000, 1)`); err != nil {
		t.Fatalf("a valid count was refused: %v", err)
	}
	for name, q := range map[string]string{
		"over the cap":  `INSERT INTO mail_sync VALUES ('zoho_mail', 'r2', '2026-12-22T10:00:00.000000000Z', 1001, 1)`,
		"negative":      `INSERT INTO mail_sync VALUES ('zoho_mail', 'r3', '2026-12-22T10:00:00.000000000Z', -1, 0)`,
		"bad more flag": `INSERT INTO mail_sync VALUES ('zoho_mail', 'r4', '2026-12-22T10:00:00.000000000Z', 5, 2)`,
		"no time":       `INSERT INTO mail_sync (integration, account_ref, unread_count, unread_more) VALUES ('zoho_mail', 'r5', 5, 0)`,
	} {
		if _, err := d.Exec(q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A fresh file reaches the same schema.
	fresh := mustSyncOpen(t, syncPath(t))
	if err := fresh.QueryRow(`SELECT count(*) FROM mail_sync`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("fresh file: %d %v", n, err)
	}
}

// GYST-323: the table holds exactly the owner's header fields and the keys the
// schema needs, in sync.db and nowhere else. The field list is pending the
// owner's confirmation; changing it is a new numbered migration and a new test.
func TestMailHeadersTableHoldsOnlyTheHeaderFields(t *testing.T) {
	d := mustSyncOpen(t, syncPath(t))
	rows, err := d.Query(`SELECT name FROM pragma_table_info('mail_headers') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		cols = append(cols, n)
	}
	if got := strings.Join(cols, ","); got != "integration,account_ref,position,received_at,sender,subject,unread" {
		t.Errorf("mail_headers columns %s", got)
	}
	for _, c := range cols {
		for _, bad := range []string{"body", "summary", "snippet", "content", "to", "cc", "bcc", "message_id", "attachment", "thread"} {
			if c == bad || (len(bad) > 3 && strings.Contains(c, bad)) {
				t.Errorf("column %s looks like %s", c, bad)
			}
		}
	}
	if _, err := d.Exec(`INSERT INTO mail_headers VALUES ('zoho_mail', 'r', 1, '2026-12-22T10:00:00.000000000Z', 'pat@example.com', 'Synthetic', 1)`); err != nil {
		t.Fatalf("a valid row was refused: %v", err)
	}
	for name, q := range map[string]string{
		"position 0":  `INSERT INTO mail_headers VALUES ('zoho_mail', 'r', 0, 't', 's', 'x', 1)`,
		"position 51": `INSERT INTO mail_headers VALUES ('zoho_mail', 'r', 51, 't', 's', 'x', 1)`,
		"bad unread":  `INSERT INTO mail_headers VALUES ('zoho_mail', 'r', 2, 't', 's', 'x', 2)`,
		"no sender":   `INSERT INTO mail_headers (integration, account_ref, position, received_at, subject, unread) VALUES ('zoho_mail', 'r', 3, 't', 'x', 1)`,
	} {
		if _, err := d.Exec(q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The table is not in the main database: no migration of lifeops.db names it.
	main, err := filepath.Glob("../../migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range main {
		b, _ := os.ReadFile(f)
		if strings.Contains(string(b), "mail_headers") || strings.Contains(string(b), "mail_ai_switch") {
			t.Errorf("%s creates a mail table in lifeops.db", f)
		}
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM schema_migrations WHERE filename = '20261225100000_mail_headers.sql'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("migration not recorded: %d %v", n, err)
	}
}
