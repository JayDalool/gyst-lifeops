package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// GYST-290 (child B of GYST-277): the SQL rules of migration
// 20261222100000_integration_clients.sql, driven through the real driver and
// the real migrations. Every value is made up. The cases reuse credCase and
// credDB from credentials_migrate_test.go: a refused case must fail on its
// LAST statement, an allowed one must touch a row.

const clientMigration = "20261222100000_integration_clients.sql"

const (
	cliGate   = `INSERT INTO integration_gates(integration,state,epoch,changed_at) VALUES('google_calendar_client','on',1,'` + credT0 + `')`
	cliTurnOn = `UPDATE integration_gates SET state='on', epoch=epoch+1, changed_at='` + credT1 + `' WHERE integration='google_calendar_client'`
	cliRevok  = `UPDATE integration_gates SET state='revoked', epoch=epoch+1, changed_at='` + credT1 + `' WHERE integration='google_calendar_client'`
)

func cliRow(uid, key string) string {
	return `INSERT INTO integration_client_secrets(uid,integration,scope_profile,epoch,generation,key_id,ciphertext,nonce,state,created_at) VALUES('` +
		uid + `','google_calendar_client','oauth.client',1,1,'` + key + `',randomblob(40),randomblob(12),'active','` + credT0 + `')`
}

type cliCase struct {
	credCase
	// leftQuery, when set, must count 0 rows after the steps: a statement that
	// "touches a row" is not proof the secret was cleared.
	leftQuery string
}

func cliCases() []cliCase {
	b := func(x ...string) []string { return append([]string{cliGate, cliRow(credUIDA, credKeyA)}, x...) }
	swap := func(s, from, to string) string { return strings.Replace(s, from, to, 1) }
	rep := strings.NewReplacer("INSERT INTO", "INSERT OR REPLACE INTO")
	self := `UPDATE integration_client_secrets SET state='revoked', ciphertext=NULL, nonce=NULL, revoked_at='` + credT1 + `' WHERE uid='` + credUIDA + `'`
	ref := `UPDATE integration_client_secrets SET ciphertext=randomblob(41), nonce=randomblob(12), generation=generation+1 WHERE uid='` + credUIDA + `' AND generation=1 AND epoch=1 AND state='active'`
	stillSecret := `SELECT count(*) FROM integration_client_secrets WHERE ciphertext IS NOT NULL OR nonce IS NOT NULL`
	n := func(name string, ok bool, steps ...string) cliCase {
		return cliCase{credCase: credCase{name, ok, steps}}
	}
	return []cliCase{
		n("no gate row", false, cliRow(credUIDA, credKeyA)),
		n("gate revoked", false, cliGate, cliRevok, cliRow(credUIDA, credKeyA)),
		n("old epoch", false, cliGate, cliRevok, cliTurnOn, cliRow(credUIDA, credKeyA)),
		n("generation 2", false, cliGate, swap(cliRow(credUIDA, credKeyA), ",1,1,", ",1,2,")),
		n("inserted revoked", false, cliGate, swap(swap(cliRow(credUIDA, credKeyA), "'active'", "'revoked'"), "randomblob(40)", "NULL")),
		n("last_used_at set at insert", false, cliGate, swap(swap(cliRow(credUIDA, credKeyA), "created_at)", "created_at,last_used_at)"), "'"+credT0+"')", "'"+credT0+"','"+credT0+"')")),
		n("integration not a client gate", false, credGate, swap(cliRow(credUIDA, credKeyA), "'google_calendar_client'", "'google_calendar'")),
		n("same uid", false, b(cliRow(credUIDA, credKeyB))...),
		n("same key id", false, b(cliRow(credUIDB, credKeyA))...),
		n("key id of a revoked row reused", false, b(self, cliRow(credUIDB, credKeyA))...),
		n("uid already a credential", false, append([]string{credGate, credRow(credUIDA, credKeyA, credAcctA), cliGate}, cliRow(credUIDA, credKeyB))...),
		n("key id already a credential", false, append([]string{credGate, credRow(credUIDA, credKeyA, credAcctA), cliGate}, cliRow(credUIDB, credKeyA))...),
		n("second active row", false, b(cliRow(credUIDB, credKeyB))...),
		n("plaintext text in ciphertext", false, cliGate, swap(cliRow(credUIDA, credKeyA), "randomblob(40)", "'fictional-plain-value-000000000'")),
		n("negative id", false, cliGate, swap(swap(cliRow(credUIDA, credKeyA), "(uid,", "(id,uid,"), "VALUES(", "VALUES(-1,")),
		n("REPLACE by uid", false, b(rep.Replace(cliRow(credUIDA, credKeyB)))...),
		n("scope changed", false, b(`UPDATE integration_client_secrets SET scope_profile='oauth.other'`)...),
		n("uid changed", false, b(`UPDATE integration_client_secrets SET uid='`+credUIDB+`'`)...),
		n("epoch changed", false, b(`UPDATE integration_client_secrets SET epoch=2`)...),
		n("id changed", false, b(`UPDATE integration_client_secrets SET id=99`)...),
		n("created_at changed", false, b(`UPDATE integration_client_secrets SET created_at='`+credT1+`'`)...),
		n("new secret, same generation", false, b(`UPDATE integration_client_secrets SET ciphertext=randomblob(41), nonce=randomblob(12)`)...),
		n("new generation, same secret", false, b(`UPDATE integration_client_secrets SET generation=2`)...),
		n("generation skipped", false, b(swap(ref, "generation+1", "generation+2"))...),
		n("key id changed, same generation", false, b(`UPDATE integration_client_secrets SET key_id='`+credKeyB+`'`)...),
		n("rotation to a key id of a credential", false, credGate, credRow(credUIDB, credKeyB, credAcctB), cliGate, cliRow(credUIDA, credKeyA),
			swap(ref, "generation=generation+1", "generation=2, key_id='"+credKeyB+"'")),
		n("revoke that also changes the key id", false, b(swap(self, "state='revoked',", "state='revoked', key_id='"+credKeyB+"',"))...),
		n("revoked touched", false, b(self, `UPDATE integration_client_secrets SET last_used_at='`+credT1+`'`)...),
		n("revoked back to active", false, b(self, `UPDATE integration_client_secrets SET state='active', ciphertext=randomblob(40), nonce=randomblob(12), revoked_at=NULL, generation=2`)...),
		n("client secret deleted", false, b(`DELETE FROM integration_client_secrets`)...),
		n("revoked client secret deleted", false, b(self, `DELETE FROM integration_client_secrets`)...),
		// must work
		n("insert with the gate on", true, b()...),
		n("refresh", true, b(ref)...),
		n("rotation to a new key", true, b(swap(ref, "generation=generation+1", "generation=2, key_id='"+credKeyB+"'"))...),
		n("last used", true, b(`UPDATE integration_client_secrets SET last_used_at='`+credT1+`'`)...),
		n("revoked by hand", true, b(self)...),
		n("saved again after a revoke", true, b(self, cliRow(credUIDB, credKeyB))...),
		{credCase{"client gate revoked clears the secret", true, b(cliRevok)}, stillSecret},
		{credCase{"client gate revoked with the clock set back", true, b(swap(cliRevok, credT1, "2020-01-01T00:00:00.000000000Z"))}, stillSecret},
	}
}

func runCli(t *testing.T, c cliCase) (d *sql.DB, at int, err error) {
	t.Helper()
	d, _ = credDB(t)
	at, err = runCredCase(d, c.credCase)
	return d, at, err
}

func TestClientSecretSQLRules(t *testing.T) {
	refused, allowed := 0, 0
	for _, c := range cliCases() {
		d, at, err := runCli(t, c)
		if (err == nil) != c.ok || (err != nil && at != len(c.steps)-1) {
			t.Errorf("WRONG %s: step %d, %v", c.name, at, err)
			continue
		}
		if c.leftQuery != "" {
			var left int
			if e := d.QueryRow(c.leftQuery).Scan(&left); e != nil || left != 0 {
				t.Errorf("%s: secret left = %d, %v", c.name, left, e)
			}
		}
		if c.ok {
			allowed++
		} else {
			refused++
		}
	}
	if refused < 30 || allowed < 7 {
		t.Fatalf("too few cases ran: refused=%d allowed=%d", refused, allowed)
	}
}

// Every client_secret_* trigger must carry at least one case: dropping it must
// turn a case red.
func TestClientSecretTriggersEachMatter(t *testing.T) {
	d0, done0 := credDB(t)
	rows, err := d0.Query(`SELECT name FROM sqlite_master WHERE type='trigger' AND name LIKE 'client_secret_%' ORDER BY 1`)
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
	if len(names) != 7 {
		t.Fatalf("expected 7 client_secret triggers, found %d: %v", len(names), names)
	}
	for _, tr := range names {
		changed := 0
		for _, c := range cliCases() {
			d, done := credDB(t)
			if _, err := d.Exec("DROP TRIGGER " + tr); err != nil {
				t.Fatal(err)
			}
			_, runErr := runCredCase(d, c.credCase)
			if (runErr == nil) != c.ok {
				changed++
			} else if c.leftQuery != "" {
				var left int
				d.QueryRow(c.leftQuery).Scan(&left)
				if left != 0 {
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

// A grant revoke leaves the client secret alone; revoking the client gate does
// not touch the grant's own credential rows. The two gates are independent.
func TestClientAndGrantGatesAreIndependent(t *testing.T) {
	active := func(d *sql.DB, table string) int {
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM ` + table + ` WHERE state='active'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	d, _ := credDB(t)
	for _, s := range []string{credGate, credRow(credUIDA, credKeyA, credAcctA), cliGate, cliRow(credUIDB, credKeyB), credRevoke} {
		if _, err := d.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if active(d, "integration_client_secrets") != 1 || active(d, "integration_credentials") != 0 {
		t.Fatal("grant revoke must clear only the grant's credentials")
	}
	d, _ = credDB(t)
	for _, s := range []string{credGate, credRow(credUIDA, credKeyA, credAcctA), cliGate, cliRow(credUIDB, credKeyB), cliRevok} {
		if _, err := d.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if active(d, "integration_client_secrets") != 0 || active(d, "integration_credentials") != 1 {
		t.Fatal("client gate revoke must clear only the client secret")
	}
	var keyID string
	var ct []byte
	if err := d.QueryRow(`SELECT key_id, ciphertext FROM integration_client_secrets`).Scan(&keyID, &ct); err != nil || keyID != credKeyB || ct != nil {
		t.Fatalf("revoked client row: key_id=%q ciphertext=%v err=%v (the key id stays, so the sweep can find the file)", keyID, ct, err)
	}
}

// ---- integration_connections ----

const (
	conGate = `INSERT INTO integration_gates(integration,state,epoch,changed_at) VALUES('google_mail','on',1,'` + credT0 + `')`
)

var conRefMain, conRefSecond = strings.Repeat("e", 32), strings.Repeat("f", 32)

// conGrant writes the grant row; extra is a column=value list appended.
func conGrant(cols, vals string) string {
	return `INSERT INTO integration_connections(integration,account_ref,updated_at` + cols + `) VALUES('google_mail','','` + credT0 + `'` + vals + `)`
}

func conAcct(ref, label, cols, vals string) string {
	return `INSERT INTO integration_connections(integration,account_ref,account_label,updated_at` + cols + `) VALUES('google_mail','` + ref + `',` + label + `,'` + credT0 + `'` + vals + `)`
}

func conCases() []credCase {
	swap := func(s, from, to string) string { return strings.Replace(s, from, to, 1) }
	main := conAcct(conRefMain, "'main'", "", "")
	second := conAcct(conRefSecond, "'second'", "", "")
	grant := conGrant(",client_id,api_base", ",'fictional-client.example','https://api.example.test'")
	c := func(name string, ok bool, steps ...string) credCase { return credCase{name, ok, steps} }
	return []credCase{
		c("a second main", false, conGate, main, conAcct(conRefSecond, "'main'", "", "")),
		c("two grant rows", false, conGate, grant, conGrant("", "")),
		c("the same account ref twice", false, conGate, main, conAcct(conRefMain, "'second'", "", "")),
		c("client_id on an account row", false, conGate, conAcct(conRefMain, "'main'", ",client_id", ",'fictional-client.example'")),
		c("api_base on an account row", false, conGate, conAcct(conRefMain, "'main'", ",api_base", ",'https://api.example.test'")),
		c("display_label on the grant row", false, conGate, conGrant(",display_label", ",'fictional label'")),
		c("external_ref on the grant row", false, conGate, conGrant(",external_ref", ",'fictional-ref'")),
		c("last_test_at on the grant row", false, conGate, conGrant(",last_test_at", ",'"+credT0+"'")),
		c("last_test_outcome on the grant row", false, conGate, conGrant(",last_test_outcome", ",'ok'")),
		c("last_sync_at on the grant row", false, conGate, conGrant(",last_sync_at", ",'"+credT0+"'")),
		c("last_error_code on the grant row", false, conGate, conGrant(",last_error_code", ",'bad_thing'")),
		c("read_enabled on the grant row", false, conGate, conGrant(",read_enabled", ",1")),
		c("write_mode ask on the grant row", false, conGate, conGrant(",write_mode", ",'ask'")),
		c("a label on the grant row", false, conGate, conGrant(",account_label", ",'main'")),
		c("NULL label on an account row", false, conGate, conAcct(conRefMain, "NULL", "", "")),
		c("label too short", false, conGate, conAcct(conRefMain, "'m'", "", "")),
		c("label too long", false, conGate, conAcct(conRefMain, "'abcdefghijklm'", "", "")),
		c("label with a capital", false, conGate, conAcct(conRefMain, "'Main'", "", "")),
		c("label with a digit", false, conGate, conAcct(conRefMain, "'main2'", "", "")),
		c("label that is an address", false, conGate, conAcct(conRefMain, "'pat@example.com'", "", "")),
		c("label that is a number", false, conGate, conAcct(conRefMain, "1234", "", "")),
		c("account ref that is a label", false, conGate, conAcct("main", "'main'", "", "")),
		c("account ref in capitals", false, conGate, conAcct(strings.Repeat("E", 32), "'main'", "", "")),
		c("account ref that is NULL", false, conGate, swap(main, "'"+conRefMain+"'", "NULL")),
		c("client gate name", false, cliGate, swap(grant, "'google_mail'", "'google_calendar_client'")),
		c("unknown gate", false, grant),
		c("client_id with a space", false, conGate, conGrant(",client_id", ",'bad id'")),
		c("api_base over http", false, conGate, conGrant(",api_base", ",'http://api.example.test'")),
		c("read_enabled 2 on an account", false, conGate, conAcct(conRefMain, "'main'", ",read_enabled", ",2")),
		c("write_mode auto on an account", false, conGate, conAcct(conRefMain, "'main'", ",write_mode", ",'auto'")),
		c("outcome that is free text", false, conGate, conAcct(conRefMain, "'main'", ",last_test_outcome", ",'it broke'")),
		c("updated_at in a local zone", false, conGate, swap(main, credT0, "2026-12-01T00:00:00-06:00")),
		// must work
		c("grant row", true, conGate, grant),
		c("grant row without a client id", true, conGate, conGrant("", "")),
		c("main and second", true, conGate, main, second),
		c("account row with every account field", true, conGate, conAcct(conRefMain, "'main'",
			",display_label,external_ref,last_test_at,last_test_outcome,last_sync_at,last_error_code,read_enabled,write_mode",
			",'fictional label','fictional-ref','"+credT0+"','scope_missing','"+credT0+"','scope_missing',1,'ask'")),
		c("grant row and two accounts", true, conGate, grant, main, second),
		c("same label under another integration", true, conGate, swap(conGate, "google_mail", "zoho_mail"), main, strings.Replace(main, "'google_mail'", "'zoho_mail'", 1)),
	}
}

func TestConnectionsKeyAndChecks(t *testing.T) {
	refused, allowed := 0, 0
	for _, c := range conCases() {
		d, done := credDB(t)
		at, err := runCredCase(d, c)
		done()
		if (err == nil) != c.ok || (err != nil && at != len(c.steps)-1) {
			t.Errorf("WRONG %s: step %d, %v", c.name, at, err)
			continue
		}
		if c.ok {
			allowed++
		} else {
			refused++
		}
	}
	if refused < 30 || allowed < 5 {
		t.Fatalf("too few cases ran: refused=%d allowed=%d", refused, allowed)
	}
}

// No column of the two new tables may be able to hold a secret in plain text:
// the only secret columns are BLOBs of integration_client_secrets, and
// integration_connections has none.
func TestClientTablesHoldNoPlaintextSecret(t *testing.T) {
	d, _ := credDB(t)
	rows, err := d.Query(`SELECT name, type FROM pragma_table_info('integration_client_secrets')`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n, ty string
		rows.Scan(&n, &ty)
		if (n == "ciphertext" || n == "nonce") != (ty == "BLOB") {
			t.Errorf("column %s has type %s", n, ty)
		}
	}
	rows.Close()
	rows, err = d.Query(`SELECT name, type FROM pragma_table_info('integration_connections')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var n, ty string
		rows.Scan(&n, &ty)
		if ty == "BLOB" || strings.Contains(n, "secret") || strings.Contains(n, "token") || strings.Contains(n, "password") {
			t.Errorf("integration_connections column %s (%s) could hold a secret", n, ty)
		}
	}
}

// ---- additive proof, two passes, rollback drill ----

type schemaObj struct{ typ, name, tbl, sql string }

func schemaOf(t *testing.T, d *sql.DB) map[string]schemaObj {
	t.Helper()
	rows, err := d.Query(`SELECT type, name, tbl_name, coalesce(sql,'') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]schemaObj{}
	for rows.Next() {
		var o schemaObj
		rows.Scan(&o.typ, &o.name, &o.tbl, &o.sql)
		out[o.typ+" "+o.name] = o
	}
	return out
}

// olderMigrations copies every migration except ours into a new folder, so a
// database can be built the way it was before this ticket.
func olderMigrations(t *testing.T) string { return migrationsBefore(t, clientMigration, false) }

// migrationsBefore copies the migrations sorted before name (and name itself
// when inclusive), so this test keeps comparing exactly the client migration
// however many later ones (GYST-322 and on) the folder gains.
func migrationsBefore(t *testing.T, name string, inclusive bool) string {
	t.Helper()
	dir := t.TempDir()
	entries, err := os.ReadDir("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() > name || (e.Name() == name && !inclusive) {
			continue
		}
		b, err := os.ReadFile(filepath.Join("../../migrations", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func openAt(t *testing.T, p string) *sql.DB {
	t.Helper()
	d, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// The migration is additive (AGENTS.md rule 7, RULES.md 2.5): it is a new file,
// it has no ALTER, DROP or RENAME outside comments, and after it runs every
// object that existed before is byte-for-byte the same, with only new tables,
// indexes and the three named triggers on old tables added. 201-era rows
// survive it untouched, and a second Migrate is a no-op.
func TestClientMigrationIsAdditive(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("../../migrations", clientMigration))
	if err != nil {
		t.Fatal(err)
	}
	var code []string
	for _, l := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			code = append(code, l)
		}
	}
	if bad := regexp.MustCompile(`(?i)\b(ALTER|DROP|RENAME|DELETE\s+FROM)\b`).FindString(strings.Join(code, "\n")); bad != "" {
		t.Fatalf("migration is not additive: it contains %q outside a comment", bad)
	}

	p := filepath.Join(t.TempDir(), "old.db")
	d := openAt(t, p)
	if err := Migrate(d, olderMigrations(t)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{credGate, credGateAI, credRow(credUIDA, credKeyA, credAcctA),
		`INSERT INTO integration_credentials(uid,integration,kind,account_ref,scope_profile,epoch,generation,key_id,ciphertext,nonce,state,created_at) VALUES('` +
			credUIDB + `','anthropic','ai_key','','anthropic.messages',1,1,'` + credKeyB + `',randomblob(40),randomblob(12),'active','` + credT0 + `')`} {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	before := schemaOf(t, d)
	dump := func() string {
		var sb strings.Builder
		for _, q := range []string{`SELECT uid,integration,kind,account_ref,key_id,hex(ciphertext) FROM integration_credentials ORDER BY id`, `SELECT integration,state,epoch FROM integration_gates ORDER BY integration`} {
			rows, err := d.Query(q)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := rows.Columns()
			for rows.Next() {
				v := make([]any, len(cols))
				ptr := make([]any, len(cols))
				for i := range v {
					ptr[i] = &v[i]
				}
				rows.Scan(ptr...)
				sb.WriteString(fmt.Sprintf("%q\n", v))
			}
			rows.Close()
		}
		return sb.String()
	}
	rowsBefore := dump()

	through := migrationsBefore(t, clientMigration, true)
	if err := Migrate(d, through); err != nil {
		t.Fatal(err)
	}
	after := schemaOf(t, d)
	allowedNew := map[string]bool{
		"table integration_client_secrets":       true,
		"table integration_connections":          true,
		"index idx_client_secret_live":           true,
		"index idx_connection_label":             true,
		"trigger client_secret_gate_revoke":      true,
		"trigger credential_client_guard_insert": true,
		"trigger credential_client_guard_key":    true,
	}
	for k, o := range before {
		if a, ok := after[k]; !ok || a.sql != o.sql {
			t.Errorf("old object %s changed or vanished", k)
		}
	}
	for k := range after {
		if _, old := before[k]; old {
			continue
		}
		if !allowedNew[k] && !strings.HasPrefix(k, "trigger client_secret_") && !strings.HasPrefix(k, "index sqlite_autoindex_integration_client") && !strings.HasPrefix(k, "index sqlite_autoindex_integration_conn") {
			t.Errorf("unexpected new object %s", k)
		}
	}
	for k, o := range after {
		if _, old := before[k]; !old && o.typ == "trigger" && o.tbl != "integration_gates" && o.tbl != "integration_credentials" && o.tbl != "integration_client_secrets" {
			t.Errorf("new trigger %s sits on an unrelated table %s", k, o.tbl)
		}
	}
	if dump() != rowsBefore {
		t.Fatal("201-era rows changed by the migration")
	}

	var n1, n2 int
	d.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&n1)
	if err := Migrate(d, through); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	d.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&n2)
	if n1 != n2 {
		t.Fatalf("second pass applied %d more files", n2-n1)
	}
	var left int
	d.QueryRow(`SELECT (SELECT count(*) FROM integration_client_secrets) + (SELECT count(*) FROM integration_connections)`).Scan(&left)
	if left != 0 {
		t.Fatalf("the migration wrote %d rows (nothing to backfill)", left)
	}
}

// rollbackSteps reads the statements the migration header documents, in order.
func rollbackSteps(t *testing.T) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("../../migrations", clientMigration))
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, l := range strings.Split(string(body), "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(l, "--"))
		if strings.HasPrefix(l, "DROP ") || strings.HasPrefix(l, "DELETE FROM schema_migrations") {
			steps = append(steps, strings.TrimSuffix(l, ";"))
		}
	}
	if len(steps) != 6 || !strings.HasPrefix(steps[0], "DROP TRIGGER") || !strings.HasPrefix(steps[3], "DROP TABLE") {
		t.Fatalf("rollback text in the migration header changed: %v", steps)
	}
	return steps
}

// The rollback of the header, drilled on a throwaway database: legal only
// while integration_client_secrets holds no row. The three triggers on the old
// tables go first; with them left behind every gate update and credential
// insert would fail on a missing table.
func TestClientMigrationRollbackDrill(t *testing.T) {
	steps := rollbackSteps(t)
	fresh := func() *sql.DB {
		d := openAt(t, filepath.Join(t.TempDir(), "r.db"))
		if err := Migrate(d, "../../migrations"); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{credGate, credRow(credUIDA, credKeyA, credAcctA)} {
			if _, err := d.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
		return d
	}

	// Negative: the tables dropped first, triggers left, breaks the old tables.
	bad := fresh()
	for _, s := range steps[3:5] {
		if _, err := bad.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bad.Exec(credRevoke); err == nil {
		t.Fatal("a gate update must fail while client_secret_gate_revoke points at a dropped table")
	}

	// The drill in the documented order.
	d := fresh()
	for _, s := range steps {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	for _, s := range []string{credRevoke, credTurnOn, strings.Replace(credRow(credUIDB, credKeyB, credAcctB), ",1,1,", ",3,1,", 1)} {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("old tables after rollback: %v", err)
		}
	}
	var n int
	d.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'client_secret_%' OR name LIKE 'credential_client_guard_%' OR name IN ('integration_client_secrets','integration_connections','idx_client_secret_live','idx_connection_label')`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d objects of the migration remain after the rollback", n)
	}
	d.QueryRow(`SELECT count(*) FROM schema_migrations WHERE filename = ?`, clientMigration).Scan(&n)
	if n != 0 {
		t.Fatal("schema_migrations still names the migration")
	}
	var old int
	d.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'credential_%'`).Scan(&old)
	if old != 11 {
		t.Fatalf("%d credential triggers after the rollback, want the 11 of GYST-201", old)
	}
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatalf("re-applying after the rollback: %v", err)
	}
	d.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name LIKE 'credential_%'`).Scan(&old)
	if old != 13 {
		t.Fatalf("%d credential triggers after re-applying, want 13", old)
	}
}

// laterMigrations is what each migration after the client one may add, and
// nothing more (GYST-322 review). A migration that is not listed may add no
// object and no column: a new migration must be reviewed and listed here.
// newColumns are nullable columns without a default added to an old table.
var laterMigrations = map[string]struct {
	newObjects []string            // "table x", "index y"
	newColumns map[string][]string // table -> columns added, in order
}{
	"20261225100000_approval_send_hold.sql": {
		newObjects: []string{"table mail_send_addresses", "index mail_send_addresses_first"},
		newColumns: map[string][]string{"approval_requests": {"send_after", "attempt_at"}},
	},
	// GYST-202 R0: two tables, their indexes and the triggers that guard the counter and the ids.
	"20261231100000_run_clock.sql": {
		newObjects: []string{"table run_clock", "table run_marks", "index idx_run_marks_seconds", "index idx_run_marks_max",
			"trigger run_clock_one", "trigger run_clock_keep", "trigger run_clock_step", "trigger run_marks_insert", "trigger run_marks_step",
			"trigger run_marks_chat", "trigger run_marks_audit", "trigger chat_id_fixed", "trigger chat_id_positive",
			"trigger audit_rows_fixed", "trigger audit_rows_id", "trigger audit_rows_replace"},
	},
	"20261226100000_assistant_turn_tainted.sql": {
		newColumns: map[string][]string{"assistant_turns": {"tainted"}},
	},
	// GYST-181: the optional serving weight of a My food.
	"20261226110000_health_food_serving_grams.sql": {
		newColumns: map[string][]string{"health_foods": {"serving_grams"}},
	},
	// GYST-356: the taint flag of a task or project made from a tainted Secretary card.
	"20261229100000_secretary_tainted_rows.sql": {
		newColumns: map[string][]string{"tasks": {"secretary_tainted"}, "projects": {"secretary_tainted"}},
	},
}

type colInfo struct {
	name, typ string
	notNull   int
	dflt      sql.NullString
	pk        int
}

func columnsOf(t *testing.T, d *sql.DB) map[string][]colInfo {
	t.Helper()
	tabs, err := d.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tabs.Next() {
		var n string
		tabs.Scan(&n)
		names = append(names, n)
	}
	tabs.Close()
	out := map[string][]colInfo{}
	for _, n := range names {
		rows, err := d.Query(`SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info('` + n + `')`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var c colInfo
			rows.Scan(&c.name, &c.typ, &c.notNull, &c.dflt, &c.pk)
			out[n] = append(out[n], c)
		}
		rows.Close()
	}
	return out
}

// Every migration after the client one is applied alone on top of the last, and
// may only add what laterMigrations lists: old objects keep their definition
// (a table may gain the listed nullable columns at the end), nothing else is new.
func TestLaterMigrationsAreAdditive(t *testing.T) {
	entries, err := os.ReadDir("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	var later []string
	for _, e := range entries {
		if !e.IsDir() && e.Name() > clientMigration && strings.HasSuffix(e.Name(), ".sql") {
			later = append(later, e.Name())
		}
	}
	d := openAt(t, filepath.Join(t.TempDir(), "later.db"))
	if err := Migrate(d, migrationsBefore(t, clientMigration, true)); err != nil {
		t.Fatal(err)
	}
	if _, ok := laterMigrations["20261225100000_approval_send_hold.sql"]; !ok {
		t.Fatal("the send-hold migration is not covered")
	}
	covered := false
	for _, name := range later {
		allowed := laterMigrations[name]
		if name == "20261225100000_approval_send_hold.sql" {
			covered = true
		}
		beforeObjs, beforeCols := schemaOf(t, d), columnsOf(t, d)
		if err := Migrate(d, migrationsBefore(t, name, true)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		afterObjs, afterCols := schemaOf(t, d), columnsOf(t, d)

		want := map[string]bool{}
		for _, k := range allowed.newObjects {
			want[k] = true
		}
		for k, o := range beforeObjs {
			a, ok := afterObjs[k]
			switch {
			case !ok:
				t.Errorf("%s: old object %s vanished", name, k)
			case a.sql != o.sql && len(allowed.newColumns[o.name]) == 0:
				t.Errorf("%s: old object %s changed", name, k)
			}
		}
		for k := range afterObjs {
			if _, old := beforeObjs[k]; !old && !want[k] {
				t.Errorf("%s: unexpected new object %s", name, k)
			}
			delete(want, k)
		}
		for k := range want {
			t.Errorf("%s: expected new object %s is missing", name, k)
		}
		// Columns: old tables keep their columns in order; only the listed
		// nullable, default-free ones are appended.
		for tbl, oldCols := range beforeCols {
			now := afterCols[tbl]
			if len(now) < len(oldCols) {
				t.Errorf("%s: table %s lost columns", name, tbl)
				continue
			}
			for i, c := range oldCols {
				if now[i] != c {
					t.Errorf("%s: column %s.%s changed", name, tbl, c.name)
				}
			}
			var added []string
			for _, c := range now[len(oldCols):] {
				added = append(added, c.name)
				if c.notNull != 0 || c.dflt.Valid || c.pk != 0 {
					t.Errorf("%s: new column %s.%s is not a plain nullable column", name, tbl, c.name)
				}
			}
			if strings.Join(added, ",") != strings.Join(allowed.newColumns[tbl], ",") {
				t.Errorf("%s: table %s gained columns %v, allowed %v", name, tbl, added, allowed.newColumns[tbl])
			}
		}
		// A new table's columns are not constrained here; its definition is the
		// migration's own and is read in review.
	}
	if !covered {
		t.Fatal("the send-hold migration was not applied by this test")
	}
}

// GYST-337: the rollback in the header of 20261226100000_assistant_turn_tainted.sql,
// run for real. An older binary ignores the column, but the documented undo
// must also work and leave the migration free to apply again.
func TestAssistantTurnTaintedRollback(t *testing.T) {
	const name = "20261226100000_assistant_turn_tainted.sql"
	body, err := os.ReadFile(filepath.Join("../../migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	var drop string
	for _, l := range strings.Split(string(body), "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(l, "--"))
		if strings.HasPrefix(l, "ALTER TABLE assistant_turns DROP COLUMN") {
			drop = strings.TrimSuffix(l, ";")
		}
	}
	if drop == "" {
		t.Fatal("the rollback statement is missing from the migration header")
	}
	d := openAt(t, filepath.Join(t.TempDir(), "taint.db"))
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	hasCol := func() bool {
		var n int
		d.QueryRow(`SELECT count(*) FROM pragma_table_info('assistant_turns') WHERE name = 'tainted'`).Scan(&n)
		return n == 1
	}
	if !hasCol() {
		t.Fatal("the column is missing after the migration")
	}
	if _, err := d.Exec(drop); err != nil {
		t.Fatalf("%s: %v", drop, err)
	}
	if _, err := d.Exec(`DELETE FROM schema_migrations WHERE filename = ?`, name); err != nil {
		t.Fatal(err)
	}
	if hasCol() {
		t.Fatal("the column remains after the rollback")
	}
	if err := Migrate(d, "../../migrations"); err != nil {
		t.Fatalf("re-applying after the rollback: %v", err)
	}
	if !hasCol() {
		t.Fatal("the column is missing after re-applying")
	}
}
