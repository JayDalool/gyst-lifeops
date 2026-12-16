package spendmeter

import (
	"fmt"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
)

// GYST-199 review (code p8 #6, security p5): the table itself refuses a row
// whose state, time and amount disagree. The worst hole was a settled row
// with a NULL cost, which SUM skips and reads as free.
func TestLedgerRefusesInconsistentRows(t *testing.T) {
	database, _, _ := newFixture(t)
	at := clock.FormatInstant(fixedNow)
	insert := func(reserved string) error {
		_, err := database.Exec(`INSERT INTO ai_spend_ledger
			(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
			VALUES ('a','t','anthropic','claude-sonnet-5','normal','reserved', `+reserved+`, '2026-12-13', 1, ?, '2026-12')`, at)
		return err
	}
	for _, bad := range []string{"0", "-5", "1.5", "NULL", "9223372036854775807", "100000000001"} {
		if err := insert(bad); err == nil {
			t.Errorf("reserved_micro %s was accepted", bad)
		}
	}
	if err := insert("100"); err != nil {
		t.Fatal(err)
	}
	stamp := "'" + at + "'"
	moves := []struct{ name, set string }{
		{"settled with NULL cost", `state='settled', settled_micro=NULL, settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='claude-sonnet-5'`},
		{"settled without time", `state='settled', settled_micro=5, input_tokens=1, output_tokens=1, served_model='claude-sonnet-5'`},
		{"settled without tokens", `state='settled', settled_micro=5, settled_at=` + stamp + `, served_model='claude-sonnet-5'`},
		{"settled without the served model", `state='settled', settled_micro=5, settled_at=` + stamp + `, input_tokens=1, output_tokens=1`},
		{"settled with a negative cost", `state='settled', settled_micro=-1, settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='x'`},
		{"settled with a fractional cost", `state='settled', settled_micro=1.5, settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='x'`},
		{"settled with an overflowing cost", `state='settled', settled_micro=9223372036854775807, settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='x'`},
		{"settled with negative cache counts", `state='settled', settled_micro=5, settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='x', cache_read_tokens=-1`},
		{"released with a cost", `state='released', settled_micro=3, settled_at=` + stamp},
		{"released with NULL cost", `state='released', settled_micro=NULL, settled_at=` + stamp},
		{"unclear with a cost", `state='unclear', settled_micro=3, settled_at=` + stamp},
		{"held with a cost", `state='held', settled_micro=3, settled_at=` + stamp},
		{"unclear without a time", `state='unclear'`},
		{"an unknown state", `state='paid', settled_micro=3, settled_at=` + stamp},
		{"expired with a cost", `state='expired', settled_micro=3`},
	}
	for _, m := range moves {
		if _, err := database.Exec(fmt.Sprintf(`UPDATE ai_spend_ledger SET %s WHERE id = 1`, m.set)); err == nil {
			t.Errorf("%s was accepted", m.name)
		}
	}
	// The valid moves still work, each from a fresh reserved row.
	good := []string{
		`state='settled', settled_micro=5, settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='claude-sonnet-5', cache_read_tokens=3`,
		`state='released', settled_micro=0, settled_at=` + stamp,
		`state='unclear', settled_at=` + stamp,
		`state='held', settled_at=` + stamp + `, input_tokens=1, output_tokens=1, served_model='claude-sonnet-5'`,
		`state='expired'`,
	}
	for i, g := range good {
		if i > 0 {
			if err := insert("100"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := database.Exec(fmt.Sprintf(`UPDATE ai_spend_ledger SET %s WHERE id = %d`, g, i+1)); err != nil {
			t.Errorf("valid move %q refused: %v", g, err)
		}
	}
}

// Two passes of the migrator leave the table and its rows alone, and the
// integrity and foreign-key checks stay clean. An older binary never reads the
// table, so rollback is "deploy it and leave the tables" (docs/runbooks/ai-spend.md).
func TestMigrationTwoPassKeepsRowsAndPassesIntegrity(t *testing.T) {
	database, _, _ := newFixture(t)
	seed(t, database, fixedNow, "settled", 100)
	seed(t, database, fixedNow, "unclear", 100)
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if n := countRows(t, database, "ai_spend_ledger"); n != 2 {
		t.Fatalf("rows after a second pass = %d, want 2", n)
	}
	var res string
	if err := database.QueryRow(`PRAGMA integrity_check`).Scan(&res); err != nil || res != "ok" {
		t.Fatalf("integrity_check = %q, %v", res, err)
	}
	rows, err := database.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reported a violation")
	}
}
