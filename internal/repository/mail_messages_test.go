package repository

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
)

func newMailStore(t *testing.T) *MailStore {
	t.Helper()
	d, err := db.OpenSync(filepath.Join(t.TempDir(), "sync.db"), filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return NewMailStore(d)
}

// GYST-308: the count and its time are one row, replaced as one; a repeat of the
// same answer leaves one row; Count says "never synced" with ok false.
func TestMailStoreReplacesAndReadsTheCount(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	if _, ok, err := s.Count(ctx, "zoho_mail", "ref"); ok || err != nil {
		t.Fatalf("never synced: %v %v", ok, err)
	}
	if err := s.ReplaceCount(ctx, "zoho_mail", "ref", 450, false, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceCount(ctx, "zoho_mail", "ref", 1000, true, t0.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	c, ok, err := s.Count(ctx, "zoho_mail", "ref")
	if err != nil || !ok || c.Unread != 1000 || !c.More || !c.At.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("count %+v %v %v", c, ok, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM mail_sync`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d rows after two replaces", n)
	}
	// A value the table refuses is an error, never a stored wrong number.
	if err := s.ReplaceCount(ctx, "zoho_mail", "ref", 1001, true, t0); err == nil {
		t.Error("a count over the cap was stored")
	}
	if c2, _, _ := s.Count(ctx, "zoho_mail", "ref"); c2.Unread != 1000 {
		t.Errorf("the refused write changed the row: %+v", c2)
	}
}

func TestMailStorePurgesByAccountAndByIntegration(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	for _, k := range []MailKey{{"zoho_mail", "a"}, {"zoho_mail", "b"}, {"google_mail", "a"}} {
		if err := s.ReplaceCount(ctx, k.Integration, k.AccountRef, 3, false, t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PurgeAccount(ctx, "zoho_mail", "a"); err != nil {
		t.Fatal(err)
	}
	keys, _ := s.Keys(ctx)
	if len(keys) != 2 {
		t.Fatalf("keys %v", keys)
	}
	if err := s.PurgeIntegration(ctx, "zoho_mail"); err != nil {
		t.Fatal(err)
	}
	keys, _ = s.Keys(ctx)
	if len(keys) != 1 || keys[0].Integration != "google_mail" {
		t.Errorf("keys %v", keys)
	}
}

func mailRows(n int) []MailHeader {
	var rows []MailHeader
	for i := 0; i < n; i++ {
		rows = append(rows, MailHeader{Sender: "pat@example.com", Subject: "Synthetic subject", Received: t0.Add(-time.Duration(i) * time.Minute), Unread: i%2 == 0})
	}
	return rows
}

// GYST-323: a missing row, and any value but 1, reads Off; On is explicit.
func TestMailSwitchFailsClosed(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	if on, err := s.MailSwitchOn(ctx); on || err != nil {
		t.Fatalf("missing row: %v %v", on, err)
	}
	if _, has, _ := s.MailSwitchRow(ctx); has {
		t.Error("a row exists before any write")
	}
	if err := s.SetMailSwitch(ctx, true, t0); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.MailSwitchOn(ctx); !on {
		t.Error("not On")
	}
	// The table refuses a value that is not 0 or 1.
	if _, err := s.db.Exec(`UPDATE mail_ai_switch SET on_flag = 2`); err == nil {
		t.Error("a switch value of 2 was stored")
	}
	if _, err := s.db.Exec(`INSERT INTO mail_ai_switch (id, on_flag, changed_at) VALUES (2, 1, 'x')`); err == nil {
		t.Error("a second switch row was stored")
	}
}

// A first connect seeds On; an existing row, On or Off, is never changed by it.
func TestSeedMailSwitchOnNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	if err := s.SeedMailSwitchOn(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.MailSwitchOn(ctx); !on {
		t.Fatal("not seeded On")
	}
	if err := s.SetMailSwitch(ctx, false, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SeedMailSwitchOn(ctx, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if on, has, _ := s.MailSwitchRow(ctx); on || !has {
		t.Errorf("an explicit Off was overwritten: %v %v", on, has)
	}
}

func TestReplaceSnapshotStoresHeadersOnlyWhenOnAndCapsAt50(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	// Off (no row): the count is stored, the headers are not, whatever is passed.
	if err := s.ReplaceSnapshot(ctx, "zoho_mail", "ref", 3, false, mailRows(5), t0); err != nil {
		t.Fatal(err)
	}
	if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 100, false); len(rows) != 0 {
		t.Fatalf("%d headers stored while Off", len(rows))
	}
	if c, ok, _ := s.Count(ctx, "zoho_mail", "ref"); !ok || c.Unread != 3 {
		t.Fatalf("count %+v", c)
	}
	s.SetMailSwitch(ctx, true, t0)
	if err := s.ReplaceSnapshot(ctx, "zoho_mail", "ref", 3, false, mailRows(60), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 100, false)
	if len(rows) != MailHeaderCap {
		t.Fatalf("%d rows, want %d", len(rows), MailHeaderCap)
	}
	if !rows[0].Received.After(rows[1].Received) || !rows[0].Unread || rows[0].Sender != "pat@example.com" {
		t.Errorf("rows %+v %+v", rows[0], rows[1])
	}
	if un, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 100, true); len(un) != 25 {
		t.Errorf("%d unread rows", len(un))
	}
	if lim, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 5, false); len(lim) != 5 {
		t.Errorf("limit gave %d", len(lim))
	}
	// A replace swaps the whole set: two rows now, not 52. nil leaves them alone.
	s.ReplaceSnapshot(ctx, "zoho_mail", "ref", 1, false, mailRows(2), t0.Add(2*time.Minute))
	if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 100, false); len(rows) != 2 {
		t.Errorf("%d rows after a replace", len(rows))
	}
	s.ReplaceSnapshot(ctx, "zoho_mail", "ref", 1, false, nil, t0.Add(3*time.Minute))
	if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 100, false); len(rows) != 2 {
		t.Errorf("a nil snapshot changed the rows: %d", len(rows))
	}
	// Off deletes the headers and keeps the count.
	s.SetMailSwitch(ctx, false, t0.Add(4*time.Minute))
	if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 100, false); len(rows) != 0 {
		t.Errorf("%d rows after Off", len(rows))
	}
	if _, ok, _ := s.Count(ctx, "zoho_mail", "ref"); !ok {
		t.Error("Off removed the count")
	}
}

func TestMailPurgeAndKeysCoverHeadersToo(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	s.SetMailSwitch(ctx, true, t0)
	for _, k := range []MailKey{{"zoho_mail", "a"}, {"zoho_mail", "b"}, {"google_mail", "a"}} {
		if err := s.ReplaceSnapshot(ctx, k.Integration, k.AccountRef, 1, false, mailRows(2), t0); err != nil {
			t.Fatal(err)
		}
	}
	// A header-only orphan: no count row.
	if _, err := s.db.Exec(`INSERT INTO mail_headers VALUES ('zoho_mail', 'orphan', 1, '2026-12-22T10:00:00.000000000Z', 'a', 'b', 0)`); err != nil {
		t.Fatal(err)
	}
	if keys, _ := s.Keys(ctx); len(keys) != 4 {
		t.Fatalf("keys %v", keys)
	}
	s.PurgeAccount(ctx, "zoho_mail", "a")
	s.PurgeAccount(ctx, "zoho_mail", "orphan")
	if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "a", 10, false); len(rows) != 0 {
		t.Error("headers survived PurgeAccount")
	}
	if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "b", 10, false); len(rows) != 2 {
		t.Error("another account lost headers")
	}
	s.PurgeIntegration(ctx, "zoho_mail")
	for _, ref := range []string{"b"} {
		if rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", ref, 10, false); len(rows) != 0 {
			t.Error("headers survived PurgeIntegration")
		}
	}
	if rows, _, _, _ := s.ListHeaders(ctx, "google_mail", "a", 10, false); len(rows) != 2 {
		t.Error("PurgeIntegration reached another integration")
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM mail_ai_switch`).Scan(&n)
	if n != 1 {
		t.Error("a purge removed the switch row")
	}
}

// GYST-323 security review: the sender and subject caps hold at store time, in
// runes, whatever the reader passed.
func TestReplaceSnapshotCapsSenderAndSubjectInRunes(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	s.SetMailSwitch(ctx, true, t0)
	long := func(n int) string { return strings.Repeat("é", n) } // two bytes per rune
	row := MailHeader{Sender: long(MailSenderCap + 40), Subject: long(MailSubjectCap + 40), Received: t0}
	if err := s.ReplaceSnapshot(ctx, "zoho_mail", "ref", 0, false, []MailHeader{row}, t0); err != nil {
		t.Fatal(err)
	}
	rows, _, _, _ := s.ListHeaders(ctx, "zoho_mail", "ref", 10, false)
	if len(rows) != 1 || len([]rune(rows[0].Sender)) != MailSenderCap || len([]rune(rows[0].Subject)) != MailSubjectCap {
		t.Fatalf("caps not applied: %+v", rows)
	}
}

// GYST-321: ListHeaders gives the rows and the synced_at of one read.
func TestListHeadersReturnsTheSyncTimeWithTheRows(t *testing.T) {
	ctx := context.Background()
	s := newMailStore(t)
	if rows, _, ok, err := s.ListHeaders(ctx, "zoho_mail", "ref", 10, false); err != nil || ok || len(rows) != 0 {
		t.Fatalf("before a sync: %d %v %v", len(rows), ok, err)
	}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if err := s.SetMailSwitch(ctx, true, at); err != nil {
		t.Fatal(err)
	}
	hs := []MailHeader{{Sender: "Fictional <a@example.invalid>", Subject: "Fictional", Received: at.Add(-time.Hour), Unread: true}}
	if err := s.ReplaceSnapshot(ctx, "zoho_mail", "ref", 1, false, hs, at); err != nil {
		t.Fatal(err)
	}
	rows, got, ok, err := s.ListHeaders(ctx, "zoho_mail", "ref", 10, false)
	if err != nil || !ok || len(rows) != 1 || !got.Equal(at) {
		t.Fatalf("after a sync: %d %v %v %v", len(rows), got, ok, err)
	}
}
