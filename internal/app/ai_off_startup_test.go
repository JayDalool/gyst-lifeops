package app

import (
	"bytes"
	"database/sql"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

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
			if sc.name != "ledger above 30 USD" && !strings.Contains(logs.String(), "spend ledger: expire stale reservations at startup failed") {
				t.Fatalf("startup expiry failure was not logged: %s", logs.String())
			}
			if strings.Contains(logs.String(), "claude") || strings.Contains(logs.String(), "api_key") {
				t.Fatalf("log names provider detail: %s", logs.String())
			}
		})
	}
}
