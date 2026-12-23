package repository

import (
	"context"
	"path/filepath"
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
