package app

import (
	"bytes"
	"context"
	"database/sql"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/db"
)

// c4 (GYST-199): the app starts, and stays up, whatever state the AI spending
// ledger is in: above the hard cap, missing or damaged. A ledger problem is logged and never stops startup.
func TestAppStartsWhateverTheSpendLedgerHolds(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte(appTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(t *testing.T, database *sql.DB, stmt string) {
		t.Helper()
		if _, err := database.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	scenarios := []struct {
		name   string
		damage func(t *testing.T, path string) (release func())
	}{
		{"ledger above 30 USD", func(t *testing.T, path string) func() {
			database, err := db.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			exec(t, database, `INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
				VALUES ('a','t','anthropic','claude-sonnet-5','normal','reserved',31000000,'2026-12-13',1,'2026-12-13T10:00:00.000000000Z','2026-12')`)
			exec(t, database, `UPDATE ai_spend_ledger SET state='settled', settled_micro=31000000, settled_at='2026-12-13T10:00:01.000000000Z', input_tokens=1, output_tokens=1, served_model='claude-sonnet-5'`)
			return func() {}
		}},
		{"ledger table missing", func(t *testing.T, path string) func() {
			database, err := db.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			exec(t, database, `DROP TABLE ai_spend_ledger`)
			return func() {}
		}},
		{"ledger table damaged", func(t *testing.T, path string) func() {
			database, err := db.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			exec(t, database, `DROP TABLE ai_spend_ledger`)
			exec(t, database, `CREATE TABLE ai_spend_ledger (id INTEGER)`)
			return func() {}
		}},
		// Rows that the table's own checks would refuse: dates that do not parse,
		// a state that does not exist, an amount that is text. Startup only
		// expires stale reservations and must not stop on them.
		{"ledger rows damaged", func(t *testing.T, path string) func() {
			database, err := db.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			exec(t, database, `DROP TABLE ai_spend_ledger`)
			exec(t, database, `CREATE TABLE ai_spend_ledger (id INTEGER PRIMARY KEY, agent TEXT, task TEXT, provider TEXT, model TEXT, class TEXT, state TEXT, reserved_micro, settled_micro, created_at TEXT, settled_at TEXT, effective_at TEXT)`)
			exec(t, database, `INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, created_at) VALUES ('a','t','x','m','normal','reserved','lots','not a date')`)
			exec(t, database, `INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, created_at) VALUES ('a','t','x','m','normal','weird',NULL,NULL)`)
			return func() {}
		}},
		// Another writer holds the database for a moment, as a reservation does.
		// Startup waits for it, then goes on.
		{"ledger locked for a moment", func(t *testing.T, path string) func() {
			database, err := db.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := database.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			go func() {
				time.Sleep(300 * time.Millisecond)
				conn.ExecContext(context.Background(), "ROLLBACK")
				conn.Close()
				database.Close()
			}()
			return func() {}
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gyst.db")
			cfg := Config{DBPath: path, MigrationsDir: "../../migrations", TemplateDir: "../../web/templates", StaticDir: "../../web/static", PasswordHash: string(hash)}
			first, err := New(cfg) // creates and migrates the file
			if err != nil {
				t.Fatal(err)
			}
			first.Close()

			release := sc.damage(t, path)
			var logs bytes.Buffer
			prev := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(prev)
			a, err := New(cfg)
			release()
			if err != nil {
				t.Fatalf("the app did not start: %v (log %s)", err, logs.String())
			}
			defer a.Close()
			rec := probe(a, http.MethodGet, "/healthz", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /healthz = %d, want 200", rec.Code)
			}
			if (sc.name == "ledger table missing" || sc.name == "ledger table damaged") && !strings.Contains(logs.String(), "spend ledger: expire stale reservations at startup failed") {
				t.Fatalf("startup expiry failure was not logged: %s", logs.String())
			}
			// The log line is fixed text: no driver error, table or column name.
			for _, leak := range []string{"no such table", "no such column", "ai_spend_ledger", "SQL logic"} {
				if strings.Contains(logs.String(), leak) {
					t.Fatalf("the log shows %q: %s", leak, logs.String())
				}
			}
			if strings.Contains(logs.String(), "claude") || strings.Contains(logs.String(), "api_key") {
				t.Fatalf("log names provider detail: %s", logs.String())
			}
		})
	}
}
