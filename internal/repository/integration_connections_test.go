package repository

import (
	"context"
	"strings"
	"testing"
)

// GYST-290: UpsertClientID, ClearClientID and GetConnectionGrant act on the
// grant row (account_ref ”) only. An account row written by child C survives
// both calls unchanged. Every value is made up.
func TestConnectionGrantTouchesOnlyTheGrantRow(t *testing.T) {
	r := newTestRepo(t)
	ctx := context.Background()
	const t0, t1, t2 = "2026-12-01T00:00:00.000000000Z", "2026-12-01T00:01:00.000000000Z", "2026-12-01T00:02:00.000000000Z"
	ref := strings.Repeat("e", 32)
	for _, s := range []string{
		`INSERT INTO integration_gates(integration,state,epoch,changed_at) VALUES('google_mail','on',1,'` + t0 + `')`,
		`INSERT INTO integration_connections(integration,account_ref,account_label,display_label,read_enabled,updated_at) VALUES('google_mail','` + ref + `','second','fictional label',1,'` + t0 + `')`,
	} {
		if _, err := r.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	accountRow := func() string {
		var s string
		if err := r.db.QueryRow(`SELECT account_label||'|'||display_label||'|'||read_enabled||'|'||coalesce(client_id,'-')||'|'||updated_at
			FROM integration_connections WHERE account_ref = ?`, ref).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	want := accountRow()

	if g, err := r.GetConnectionGrant(ctx, "google_mail"); err != nil || g != nil {
		t.Fatalf("no grant row yet: %v %v", g, err)
	}
	if err := r.UpsertClientID(ctx, "google_mail", "fictional-client.example", t1); err != nil {
		t.Fatal(err)
	}
	if err := r.UpsertClientID(ctx, "google_mail", "fictional-client-2.example", t2); err != nil {
		t.Fatalf("a second save replaces the first: %v", err)
	}
	g, err := r.GetConnectionGrant(ctx, "google_mail")
	if err != nil || g == nil || g.ClientID != "fictional-client-2.example" || g.UpdatedAt != t2 {
		t.Fatalf("grant after two saves: %+v %v", g, err)
	}
	if got := accountRow(); got != want {
		t.Fatalf("UpsertClientID changed the account row: %q -> %q", want, got)
	}

	if err := r.ClearClientID(ctx, "google_mail", t2); err != nil {
		t.Fatal(err)
	}
	if g, err = r.GetConnectionGrant(ctx, "google_mail"); err != nil || g == nil || g.ClientID != "" {
		t.Fatalf("grant after clear: %+v %v", g, err)
	}
	if got := accountRow(); got != want {
		t.Fatalf("ClearClientID changed the account row: %q -> %q", want, got)
	}
	// Clearing where nothing was saved is not an error.
	if err := r.ClearClientID(ctx, "zoho_mail", t2); err != nil {
		t.Fatalf("clear without a row: %v", err)
	}
	var n int
	r.db.QueryRow(`SELECT count(*) FROM integration_connections`).Scan(&n)
	if n != 2 {
		t.Fatalf("rows = %d, want the grant row and the one account row", n)
	}
	// A client ID is a plain text column the schema validates: a bad one is refused.
	if err := r.UpsertClientID(ctx, "google_mail", "bad id", t2); err == nil {
		t.Fatal("a client ID with a space was accepted")
	}
}
