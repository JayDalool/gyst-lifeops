//go:build devscripted

package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/devscripted"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-323: the synthetic mail source of the scripted build, through the real
// handler, Settings switch and list_mail gate. Every value is made up.

// useScriptedMail wires the fixture to a temp sync.db and returns the raw handle,
// so a test can look at the stored rows with plain SQL.
func useScriptedMail(t *testing.T, f *secFixture) *sql.DB {
	t.Helper()
	sdb, err := db.OpenSync(filepath.Join(t.TempDir(), "sync.db"), filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	if err := f.h.UseDevScriptedMail(context.Background(), repository.NewMailStore(sdb)); err != nil {
		t.Fatal(err)
	}
	return sdb
}

func syncCount(t *testing.T, sdb *sql.DB, q string) int {
	t.Helper()
	var n int
	if err := sdb.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The fixture goes through ReplaceSnapshot into the run's own sync.db: the rows
// are really stored, with the header-only columns, and Off purges them (the count
// stays) and On brings them back.
func TestScriptedMailFixtureIsStoredThroughReplaceSnapshot(t *testing.T) {
	f, _ := newScriptedFixture(t)
	sdb := useScriptedMail(t, f)
	if n := syncCount(t, sdb, `SELECT COUNT(*) FROM mail_headers`); n != 3 {
		t.Fatalf("stored rows = %d, want 3", n)
	}
	var cols []string
	rs, err := sdb.Query(`SELECT name FROM pragma_table_info('mail_headers') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	for rs.Next() {
		var c string
		rs.Scan(&c)
		cols = append(cols, c)
	}
	rs.Close()
	if got, want := strings.Join(cols, ","), "integration,account_ref,position,received_at,sender,subject,unread"; got != want {
		t.Fatalf("mail_headers columns = %s, want %s", got, want)
	}
	if n := syncCount(t, sdb, `SELECT COUNT(*) FROM mail_headers WHERE sender NOT LIKE '%@example.com' OR subject NOT LIKE 'Synthetic %'`); n != 0 {
		t.Fatalf("%d stored rows are not made up", n)
	}
	if n := syncCount(t, sdb, `SELECT unread_count FROM mail_sync`); n != 2 {
		t.Fatalf("stored unread count = %d, want 2", n)
	}
	ctx := context.Background()
	if err := f.h.Mail.SetMailSwitch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := syncCount(t, sdb, `SELECT COUNT(*) FROM mail_headers`); n != 0 {
		t.Fatalf("Off left %d rows", n)
	}
	if n := syncCount(t, sdb, `SELECT COUNT(*) FROM mail_sync`); n != 1 {
		t.Fatalf("Off dropped the count: %d rows", n)
	}
	if err := f.h.Mail.SetMailSwitch(ctx, true); err != nil {
		t.Fatal(err)
	}
	if n := syncCount(t, sdb, `SELECT COUNT(*) FROM mail_headers`); n != 3 {
		t.Fatalf("On stored %d rows, want 3", n)
	}
}

func TestScriptedMailQuestionWithSwitchOnListsFixtureRows(t *testing.T) {
	f, _ := newScriptedFixture(t)
	useScriptedMail(t, f)
	if rec := f.ask("scripted: list my mail"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d", rec.Code)
	}
	wantAll(t, f.page(), devscripted.Prefix, "list_mail", "answered with 3 items")
}

func TestScriptedMailSwitchOffReadsNothingAndDropsRows(t *testing.T) {
	f, _ := newScriptedFixture(t)
	useScriptedMail(t, f)
	// Off during use: the real endpoint, with the real password guard.
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	rec := f.do(http.MethodPost, "/settings/secretary-mail", url.Values{"action": {"off"}, "password": {testPassword}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("off = %d", rec.Code)
	}
	ctx := context.Background()
	if f.h.Mail.MailSwitch(ctx) {
		t.Fatal("switch still On")
	}
	if rows, _, _, err := f.h.Mail.StoredHeaders(ctx, 10, false); err != services.ErrMailOff || len(rows) != 0 {
		t.Fatalf("Off read %d rows, err %v", len(rows), err)
	}
	f.ask("scripted: list my mail")
	page := f.page()
	if strings.Contains(page, "answered with") {
		t.Error("list_mail ran with the switch Off")
	}
	// On puts the made-up rows back.
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	if rec := f.do(http.MethodPost, "/settings/secretary-mail", url.Values{"action": {"on"}, "password": {testPassword}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("on = %d", rec.Code)
	}
	if rows, _, ok, err := f.h.Mail.StoredHeaders(ctx, 10, false); err != nil || !ok || len(rows) != 3 {
		t.Fatalf("On: %d rows, ok %v, err %v", len(rows), ok, err)
	}
}

func TestScriptedMailFixtureHoldsOnlyMadeUpValues(t *testing.T) {
	f, _ := newScriptedFixture(t)
	useScriptedMail(t, f)
	rows, _, _, _ := f.h.Mail.StoredHeaders(context.Background(), 10, false)
	if len(rows) == 0 {
		t.Fatal("no fixture rows")
	}
	for _, r := range rows {
		if !strings.HasSuffix(r.Sender, "@example.com") || !strings.HasPrefix(r.Subject, "Synthetic ") {
			t.Errorf("not a made-up row: %q %q", r.Sender, r.Subject)
		}
	}
}
