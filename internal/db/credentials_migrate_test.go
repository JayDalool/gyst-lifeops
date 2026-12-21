package db

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-201 K1: the credential store's SQL rules, driven through the real Go
// driver and the real migration. Every value is made up. Each case lists the
// statements to run; a refused case must fail on its LAST statement (the
// earlier ones are set-up), an allowed one must succeed and touch a row.

const (
	credT0 = "2026-12-01T00:00:00.000000000Z"
	credT1 = "2026-12-01T00:01:00.000000000Z"
)

var credUIDA, credUIDB = strings.Repeat("a", 32), strings.Repeat("b", 32)
var credKeyA, credKeyB = strings.Repeat("1", 32), strings.Repeat("2", 32)
var credAcctA, credAcctB = strings.Repeat("c", 32), strings.Repeat("d", 32)

const (
	credGate   = `INSERT INTO integration_gates(integration,state,epoch,changed_at) VALUES('google_calendar','on',1,'` + credT0 + `')`
	credGateAI = `INSERT INTO integration_gates(integration,state,epoch,changed_at) VALUES('anthropic','on',1,'` + credT0 + `')`
	credRevoke = `UPDATE integration_gates SET state='revoked', epoch=epoch+1, changed_at='` + credT1 + `' WHERE integration='google_calendar'`
	credTurnOn = `UPDATE integration_gates SET state='on', epoch=epoch+1, changed_at='` + credT1 + `' WHERE integration='google_calendar'`
)

func credRow(uid, key, acct string) string {
	return `INSERT INTO integration_credentials(uid,integration,kind,account_ref,scope_profile,epoch,generation,key_id,ciphertext,nonce,state,created_at) VALUES('` +
		uid + `','google_calendar','oauth_refresh','` + acct + `','google_calendar.read',1,1,'` + key + `',randomblob(40),randomblob(12),'active','` + credT0 + `')`
}

type credCase struct {
	name  string
	ok    bool
	steps []string
}

func credCases() []credCase {
	b := func(x ...string) []string {
		return append([]string{credGate, credRow(credUIDA, credKeyA, credAcctA)}, x...)
	}
	two := func(x ...string) []string {
		return append([]string{credGate, credRow(credUIDA, credKeyA, credAcctA), credRow(credUIDB, credKeyB, credAcctB)}, x...)
	}
	rep := strings.NewReplacer("INSERT INTO", "INSERT OR REPLACE INTO")
	swap := func(s, from, to string) string { return strings.Replace(s, from, to, 1) }
	self := `UPDATE integration_credentials SET state='revoked', ciphertext=NULL, nonce=NULL, revoked_at='` + credT1 + `' WHERE uid='` + credUIDA + `'`
	ref := `UPDATE integration_credentials SET ciphertext=randomblob(41), nonce=randomblob(12), generation=generation+1 WHERE uid='` + credUIDA + `' AND generation=1 AND epoch=1 AND state='active'`
	return []credCase{
		{"two active for one account", false, b(credRow(credUIDB, credKeyB, credAcctA))},
		{"same uid", false, b(credRow(credUIDA, credKeyB, credAcctB))},
		{"same key id", false, b(credRow(credUIDB, credKeyA, credAcctB))},
		{"key id of a revoked row reused", false, b(self, credRow(credUIDB, credKeyA, credAcctB))},
		{"app password kind", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "oauth_refresh", "app_password")}},
		{"server token kind", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "oauth_refresh", "api_token")}},
		{"ai key under another integration", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "oauth_refresh", "ai_key")}},
		{"oauth under an ai integration", false, []string{credGateAI, swap(credRow(credUIDA, credKeyA, credAcctA), "'google_calendar'", "'anthropic'")}},
		{"plaintext text in ciphertext", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "randomblob(40)", "'fictional-plain-value-000000000'")}},
		{"short nonce", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "randomblob(12)", "randomblob(11)")}},
		{"no ciphertext while active", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "randomblob(40)", "NULL")}},
		{"account ref that is an address", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), credAcctA, "a@example.test")}},
		{"no gate row", false, []string{credRow(credUIDA, credKeyA, credAcctA)}},
		{"insert while revoked", false, []string{credGate, credRevoke, credRow(credUIDA, credKeyA, credAcctA)}},
		{"insert with an old epoch", false, []string{credGate, credRevoke, credTurnOn, credRow(credUIDA, credKeyA, credAcctA)}},
		{"insert as generation 2", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), ",1,1,", ",1,2,")}},
		{"insert with a month 13 instant", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "'"+credT0+"')", "'2026-13-01T00:00:00.000000000Z')")}},
		{"insert with a number as the uid", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "VALUES('"+credUIDA+"'", "VALUES(12345678901234567890123456789012")}},
		{"insert with a negative id", false, []string{credGate, swap(swap(credRow(credUIDA, credKeyA, credAcctA), "(uid,", "(id,uid,"), "VALUES(", "VALUES(-1,")}},
		{"insert with a null account", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "'"+credAcctA+"'", "NULL")}},
		{"insert with a null scope", false, []string{credGate, swap(credRow(credUIDA, credKeyA, credAcctA), "'google_calendar.read'", "NULL")}},
		{"new secret, same generation", false, b(`UPDATE integration_credentials SET ciphertext=randomblob(41), nonce=randomblob(12)`)},
		{"new nonce only", false, b(`UPDATE integration_credentials SET nonce=randomblob(12)`)},
		{"new generation, same nonce", false, b(`UPDATE integration_credentials SET ciphertext=randomblob(41), generation=2`)},
		{"new generation, same secret", false, b(`UPDATE integration_credentials SET generation=2`)},
		{"generation skipped", false, b(swap(ref, "generation+1", "generation+2"))},
		{"generation back", false, b(ref, `UPDATE integration_credentials SET ciphertext=randomblob(41), nonce=randomblob(12), generation=1`)},
		{"key id changed, same generation", false, b(`UPDATE integration_credentials SET key_id='` + credKeyB + `'`)},
		{"key id of another row", false, two(swap(ref, "generation=generation+1", "generation=2, key_id='"+credKeyB+"'"))},
		{"scope changed", false, b(`UPDATE integration_credentials SET scope_profile='google_calendar.write'`)},
		{"account changed", false, b(`UPDATE integration_credentials SET account_ref='` + credAcctB + `'`)},
		{"uid changed", false, b(`UPDATE integration_credentials SET uid='` + credUIDB + `'`)},
		{"integration changed", false, append([]string{swap(credGate, "google_calendar", "ms_calendar")}, b(`UPDATE integration_credentials SET integration='ms_calendar'`)...)},
		{"epoch changed", false, b(`UPDATE integration_credentials SET epoch=2`)},
		{"id changed", false, b(`UPDATE integration_credentials SET id=99`)},
		{"revoked but ciphertext kept", false, b(`UPDATE integration_credentials SET state='revoked', revoked_at='` + credT1 + `'`)},
		{"revoked without an instant", false, b(`UPDATE integration_credentials SET state='revoked', ciphertext=NULL, nonce=NULL`)},
		{"revoke that also changes the key id", false, b(swap(self, "state='revoked',", "state='revoked', key_id='"+credKeyB+"',"))},
		{"revoke that also changes the generation", false, b(swap(self, "state='revoked',", "state='revoked', generation=5,"))},
		{"revoked back to active", false, b(self, `UPDATE integration_credentials SET state='active', ciphertext=randomblob(40), nonce=randomblob(12), revoked_at=NULL, generation=2`)},
		{"revoked touched", false, b(self, `UPDATE integration_credentials SET last_used_at='`+credT1+`'`)},
		{"credential deleted", false, b(`DELETE FROM integration_credentials`)},
		{"revoked credential deleted", false, b(self, `DELETE FROM integration_credentials`)},
		{"gate deleted", false, []string{credGate, `DELETE FROM integration_gates`}},
		{"gate epoch kept", false, []string{credGate, swap(credRevoke, "epoch=epoch+1,", "")}},
		{"gate epoch back", false, []string{credGate, credRevoke, `UPDATE integration_gates SET state='on', epoch=1`}},
		{"gate epoch +2", false, []string{credGate, swap(credRevoke, "epoch+1", "epoch+2")}},
		{"gate epoch moved without a state change", false, []string{credGate, `UPDATE integration_gates SET epoch=epoch+1`}},
		{"gate renamed", false, []string{credGate, `UPDATE integration_gates SET integration='x_y', state='revoked', epoch=2`}},
		{"gate renamed to NULL", false, []string{credGate, credRevoke, `UPDATE integration_gates SET integration=NULL, state='on', epoch=3`}},
		{"gate REPLACE", false, []string{credGate, credRevoke, rep.Replace(credGate)}},
		{"gate REPLACE by rowid", false, []string{credGate, swap(swap(rep.Replace(credGateAI), "(integration,", "(rowid,integration,"), "VALUES(", "VALUES(1,")}},
		{"gate inserted at epoch 2", false, []string{swap(credGate, "'on',1", "'on',2")}},
		{"gate inserted revoked", false, []string{swap(credGate, "'on',1", "'revoked',1")}},
		{"gate inserted at rowid -1", false, []string{swap(swap(credGate, "(integration,", "(rowid,integration,"), "VALUES(", "VALUES(-1,")}},
		{"gate with a number as its name", false, []string{swap(credGate, "VALUES('google_calendar'", "VALUES(123456")}},
		{"gate with a month 13 instant", false, []string{swap(credGate, credT0, "2026-13-01T00:00:00.000000000Z")}},
		{"credential REPLACE by uid", false, b(rep.Replace(credRow(credUIDA, credKeyB, credAcctB)))},
		{"credential REPLACE by key id", false, b(rep.Replace(credRow(credUIDB, credKeyA, credAcctB)))},
		{"credential REPLACE by account", false, b(rep.Replace(credRow(credUIDB, credKeyB, credAcctA)))},
		{"credential REPLACE by id", false, b(swap(swap(rep.Replace(credRow(credUIDB, credKeyB, credAcctB)), "(uid,", "(id,uid,"), "VALUES(", "VALUES(1,"))},
		{"UPDATE OR REPLACE key id", false, two(swap(swap(ref, "generation=generation+1", "generation=2, key_id='"+credKeyB+"'"), "UPDATE ", "UPDATE OR REPLACE "))},
		{"UPDATE OR REPLACE uid", false, two(`UPDATE OR REPLACE integration_credentials SET uid='` + credUIDB + `' WHERE uid='` + credUIDA + `'`)},
		{"UPDATE OR REPLACE gate rowid", false, []string{credGate, credGateAI, `UPDATE OR REPLACE integration_gates SET rowid=2 WHERE rowid=1`}},
		{"local instant", false, []string{swap(credGate, credT0, "2026-12-01T00:00:00-06:00")}},
		// GYST-290: the two guards on this table that keep it apart from
		// integration_client_secrets.
		{"credential under a client gate name", false, []string{cliGate, swap(credRow(credUIDA, credKeyA, credAcctA), "'google_calendar'", "'google_calendar_client'")}},
		{"credential uid already a client secret", false, []string{credGate, cliGate, cliRow(credUIDA, credKeyA), credRow(credUIDA, credKeyB, credAcctA)}},
		{"credential key id already a client secret", false, []string{credGate, cliGate, cliRow(credUIDA, credKeyA), credRow(credUIDB, credKeyA, credAcctA)}},
		{"credential rotated onto a client secret key id", false, []string{credGate, cliGate, cliRow(credUIDA, credKeyA), credRow(credUIDB, credKeyB, credAcctA),
			`UPDATE integration_credentials SET ciphertext=randomblob(41), nonce=randomblob(12), generation=2, key_id='` + credKeyA + `' WHERE uid='` + credUIDB + `'`}},
		// must work
		{"refresh", true, b(ref)},
		{"rotation to a new key", true, b(swap(ref, "generation=generation+1", "generation=2, key_id='"+credKeyB+"'"))},
		{"last used", true, b(`UPDATE integration_credentials SET last_used_at='` + credT1 + `'`)},
		{"one account revoked", true, two(self)},
		{"gate revoked", true, b(credRevoke)},
		{"connected again after a revoke", true, b(credRevoke, credTurnOn, swap(credRow(credUIDB, credKeyB, credAcctA), ",1,1,", ",3,1,"))},
		{"reconnect one account", true, b(self, credRow(credUIDB, credKeyB, credAcctA))},
		{"revoke with the clock set back", true, []string{credGate, credRow(credUIDA, credKeyA, credAcctA), swap(credRevoke, credT1, "2020-01-01T00:00:00.000000000Z")}},
		{"two accounts of one integration", true, two()},
	}
}

// credTemplate holds one migrated database in memory (not a leftover file in
// /tmp): the first test builds it in its own temp folder, which Go removes.
var credTemplate []byte

// credDB returns a fresh copy of a fully migrated database.
// done closes it and deletes its folder at once: a loop of hundreds of cases
// must not hold hundreds of copies until the test ends.
func credDB(t *testing.T) (d *sql.DB, done func()) {
	t.Helper()
	if credTemplate == nil {
		p := filepath.Join(t.TempDir(), "t.db")
		d, err := Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := Migrate(d, "../../migrations"); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		d.Close()
		if credTemplate, err = os.ReadFile(p); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.MkdirTemp("", "credcase")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "c.db")
	if err := os.WriteFile(dst, credTemplate, 0o600); err != nil {
		os.RemoveAll(dir)
		t.Fatal(err)
	}
	d, err = Open(dst)
	if err != nil {
		os.RemoveAll(dir)
		t.Fatal(err)
	}
	done = func() { d.Close(); os.RemoveAll(dir) }
	t.Cleanup(done)
	return d, done
}

func runCredCase(d *sql.DB, c credCase) (int, error) {
	for i, s := range c.steps {
		r, err := d.Exec(s)
		if err != nil {
			return i, err
		}
		if n, _ := r.RowsAffected(); n == 0 && i == len(c.steps)-1 {
			return i, errors.New("no row touched")
		}
	}
	return len(c.steps), nil
}

func TestCredentialSQLRules(t *testing.T) {
	refused, allowed := 0, 0
	for _, c := range credCases() {
		d, done := credDB(t)
		at, err := runCredCase(d, c)
		done()
		if (err == nil) != c.ok || (err != nil && at != len(c.steps)-1) || (err != nil && err.Error() == "no row touched") {
			t.Errorf("WRONG %s: step %d, %v", c.name, at, err)
			continue
		}
		if c.ok {
			allowed++
		} else {
			refused++
		}
	}
	if refused < 50 || allowed < 8 {
		t.Fatalf("too few cases ran: refused=%d allowed=%d", refused, allowed)
	}
	// The one gate statement leaves no secret behind.
	d, _ := credDB(t)
	if _, err := runCredCase(d, credCase{steps: []string{credGate, credRow(credUIDA, credKeyA, credAcctA), credRow(credUIDB, credKeyB, credAcctB), credRevoke}}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := d.QueryRow(`SELECT count(*) FROM integration_credentials WHERE ciphertext IS NOT NULL OR nonce IS NOT NULL OR state<>'revoked'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("secrets left after the gate statement = %d, %v", left, err)
	}
}

// Every trigger must carry at least one case: dropping it must turn a case red.
func TestCredentialTriggersEachMatter(t *testing.T) {
	d0, done0 := credDB(t)
	rows, err := d0.Query(`SELECT name FROM sqlite_master WHERE type='trigger' AND name LIKE 'credential_%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		names = append(names, s)
	}
	rows.Close()
	done0()
	// 11 of GYST-201 plus credential_client_guard_insert and _key (GYST-290).
	if len(names) != 13 {
		t.Fatalf("expected 13 credential triggers, found %d: %v", len(names), names)
	}
	for _, tr := range names {
		changed := 0
		for _, c := range credCases() {
			d, done := credDB(t)
			if _, err := d.Exec("DROP TRIGGER " + tr); err != nil {
				t.Fatal(err)
			}
			_, err := runCredCase(d, c)
			if (err == nil) != c.ok {
				changed++
			} else if c.name == "gate revoked" {
				var n int
				d.QueryRow(`SELECT count(*) FROM integration_credentials WHERE ciphertext IS NOT NULL`).Scan(&n)
				if n != 0 {
					changed++
				}
			}
			done()
		}
		if changed == 0 {
			t.Errorf("trigger %s carries no case", tr)
		}
	}
}

// The older binary case: both tables are new, so a database that already holds
// every older migration upgrades by one file, and running Migrate again is a
// no-op (two passes).
func TestCredentialMigrationTwoPass(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	var before int
	d.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&before)
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	var after int
	d.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&after)
	if before != after {
		t.Fatalf("second pass applied %d more files", after-before)
	}
	for _, name := range []string{"integration_gates", "integration_credentials"} {
		var n int
		d.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
		if n != 1 {
			t.Fatalf("table %s missing", name)
		}
	}
	// No text column may hold a value: the only secret columns are BLOBs.
	rows, err := d.Query(`SELECT name, type FROM pragma_table_info('integration_credentials')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n, ty string
		rows.Scan(&n, &ty)
		if (n == "ciphertext" || n == "nonce") != (ty == "BLOB") {
			t.Fatalf("column %s has type %s", n, ty)
		}
	}
}
