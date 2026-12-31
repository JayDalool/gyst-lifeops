package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
)

// execSync runs one statement on the test's sync.db through a second handle.
func execSync(t *testing.T, m *mailEnv, q string) {
	t.Helper()
	d, err := db.OpenSync(m.sdb, filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(q); err != nil {
		t.Fatal(err)
	}
}

// dumpSync is every byte of the sync.db file and its side files.
func dumpSync(t *testing.T, path string) []byte {
	t.Helper()
	var out []byte
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if b, err := os.ReadFile(path + suffix); err == nil {
			out = append(out, b...)
		}
	}
	return out
}

// GYST-323: mail headers under the owner's standing authorization. Every sender,
// subject and address is made up (the fake in mail_sync_test.go).

func (m *mailEnv) headers(t *testing.T) []repository.MailHeader {
	t.Helper()
	rows, _, _, err := m.syncer.Store.ListHeaders(context.Background(), IntegrationZohoMail, m.ref(t), 100, false)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (m *mailEnv) allHeaderKeys(t *testing.T) int {
	t.Helper()
	keys, err := m.syncer.Store.Keys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(keys)
}

// With the switch On a sync stores the four fields of each message and nothing
// else; the sync.db file holds no marker from a field that is not allowed.
func TestMailSyncStoresOnlyTheFourHeaderFieldsWhenOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t) // a first connect writes On
	m.fake.set(func(f *mailFake) { f.unread, f.allRows = 2, 3 })
	m.syncer.Sync(ctx)
	rows := m.headers(t)
	if len(rows) != 3 {
		t.Fatalf("%d rows", len(rows))
	}
	for _, r := range rows {
		if !strings.Contains(r.Sender, plantedName) || r.Subject != plantedSubj || r.Received.IsZero() || !r.Unread {
			t.Errorf("row %+v", r)
		}
	}
	if !rows[0].Received.After(rows[1].Received) {
		t.Errorf("not newest first: %v %v", rows[0].Received, rows[1].Received)
	}
	if len(m.fake.listStatuses) == 0 || m.fake.listStatuses[len(m.fake.listStatuses)-1] != "all" {
		t.Errorf("statuses %v", m.fake.listStatuses)
	}
	raw := string(dumpSync(t, m.sdb))
	for _, bad := range []string{"snippet", "messageId", "threadId", "hasAttachment", mailAccount} {
		if strings.Contains(raw, bad) {
			t.Errorf("%q reached sync.db", bad)
		}
	}
}

// KEY TEST: with the switch Off, or its row missing, the sync asks Zoho for no
// header at all and stores none. Without the gate in read() the all-status list
// would be requested and the rows stored.
func TestMailSwitchOffReadsNoHeaders(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, name := range []string{"explicit off", "missing row"} {
		t.Run(name, func(t *testing.T) {
			m := newMailEnv(t)
			m.connect(t)
			if name == "explicit off" {
				if err := m.syncer.SetMailSwitch(ctx, false); err != nil {
					t.Fatal(err)
				}
			} else {
				execSync(t, m, `DELETE FROM mail_ai_switch`)
			}
			if m.syncer.MailSwitch(ctx) {
				t.Fatal("the switch reads On")
			}
			m.fake.set(func(f *mailFake) { f.unread, f.allRows = 2, 3 })
			m.syncer.Sync(ctx)
			for _, st := range m.fake.listStatuses {
				if st == "all" {
					t.Error("a header list was requested with the switch Off")
				}
			}
			if n := len(m.headers(t)); n != 0 {
				t.Errorf("%d headers stored", n)
			}
			if c, ok := m.stored(t); !ok || c.Unread != 2 {
				t.Errorf("the count was not stored: %+v", c)
			}
			if _, _, _, err := m.syncer.StoredHeaders(ctx, 10, false); !errors.Is(err, ErrMailOff) {
				t.Errorf("StoredHeaders with the switch Off: %v", err)
			}
		})
	}
}

// Off deletes every stored header at once and keeps the count; the next sync
// stores the count only; On queues a sync and the headers come back.
func TestMailSwitchOffPurgesAndOnReturns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.fake.set(func(f *mailFake) { f.unread, f.allRows = 2, 3 })
	m.syncer.Sync(ctx)
	if len(m.headers(t)) != 3 {
		t.Fatal("no headers to purge")
	}
	if err := m.syncer.SetMailSwitch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if len(m.headers(t)) != 0 {
		t.Error("headers survived Off")
	}
	if _, ok := m.stored(t); !ok {
		t.Error("Off removed the count")
	}
	m.tick()
	m.syncer.Sync(ctx)
	if len(m.headers(t)) != 0 {
		t.Error("a sync stored headers while Off")
	}
	before := m.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'zoho_mail.sync'`)
	m.tick()
	if err := m.syncer.SetMailSwitch(ctx, true); err != nil {
		t.Fatal(err)
	}
	if m.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'zoho_mail.sync'`) != before+1 {
		t.Error("On queued no sync")
	}
	m.syncer.Sync(ctx)
	if len(m.headers(t)) != 3 {
		t.Errorf("%d headers after On", len(m.headers(t)))
	}
}

// A failed read keeps the old rows; at most 50 rows are kept.
func TestMailHeaderReadFailureKeepsOldRowsAndCapIs50(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.fake.set(func(f *mailFake) { f.unread, f.allRows = 1, 80 })
	m.syncer.Sync(ctx)
	if n := len(m.headers(t)); n != 50 {
		t.Fatalf("%d rows, want 50", n)
	}
	m.fake.force("list", fakeAnswer{status: 500, body: "x"})
	m.tick()
	m.syncer.Sync(ctx)
	if n := len(m.headers(t)); n != 50 {
		t.Errorf("a failed read changed the rows: %d", n)
	}
}

// A first connect writes On with one audit row; a reconnect or a later connect
// never overwrites an explicit Off.
func TestMailFirstConnectWritesOnAndReconnectKeepsOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	if m.syncer.MailSwitch(ctx) {
		t.Fatal("On before any connect")
	}
	m.connect(t)
	if !m.syncer.MailSwitch(ctx) {
		t.Fatal("first connect did not write On")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'secretary.mail_on'`); n != 1 {
		t.Errorf("%d audit rows after the first connect", n)
	}
	if err := m.syncer.SetMailSwitch(ctx, false); err != nil {
		t.Fatal(err)
	}
	m.tick()
	if err := m.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-mail-2"); err != nil { // reconnect
		t.Fatal(err)
	}
	if m.syncer.MailSwitch(ctx) {
		t.Error("a reconnect turned an explicit Off back On")
	}
	if err := m.oc.Disconnect(ctx, IntegrationZohoMail, LabelCompany, actorFor()); err != nil {
		t.Fatal(err)
	}
	m.tick()
	if err := m.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-mail-3"); err != nil { // connect again
		t.Fatal(err)
	}
	if m.syncer.MailSwitch(ctx) {
		t.Error("a later connect turned an explicit Off back On")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'secretary.mail_on'`); n != 1 {
		t.Errorf("%d audit rows after reconnects", n)
	}
}

// Disconnect, reconnect, revoke and sweep each leave zero headers and zero count
// rows for that account.
func TestMailHeadersPurgedOnDisconnectReconnectRevokeAndSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	synced := func(m *mailEnv) {
		m.tick()
		m.fake.set(func(f *mailFake) { f.unread, f.allRows = 2, 3 })
		m.syncer.Sync(ctx)
		if len(m.headers(t)) == 0 {
			t.Fatal("no headers to purge")
		}
	}
	empty := func(m *mailEnv, what string) {
		t.Helper()
		if n := m.allHeaderKeys(t); n != 0 {
			t.Errorf("%s: %d mail rows left", what, n)
		}
	}
	t.Run("disconnect", func(t *testing.T) {
		m := newMailEnv(t)
		m.connect(t)
		synced(m)
		m.oc.Disconnect(ctx, IntegrationZohoMail, LabelCompany, actorFor())
		empty(m, "disconnect")
	})
	t.Run("reconnect", func(t *testing.T) {
		m := newMailEnv(t)
		m.connect(t)
		synced(m)
		m.tick()
		if err := m.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-mail-2"); err != nil {
			t.Fatal(err)
		}
		empty(m, "reconnect")
	})
	t.Run("revoke", func(t *testing.T) {
		m := newMailEnv(t)
		m.connect(t)
		synced(m)
		if _, err := m.gate.Revoke(ctx, IntegrationZohoMail); err != nil {
			t.Fatal(err)
		}
		if err := m.syncer.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		empty(m, "revoke")
	})
	t.Run("sweep orphan", func(t *testing.T) {
		m := newMailEnv(t)
		m.connect(t)
		synced(m)
		// A header-only orphan: no count row, no account.
		execSync(t, m, `INSERT INTO mail_headers VALUES ('zoho_mail', 'orphan-ref', 1, '2026-12-22T10:00:00.000000000Z', 'a', 'b', 1)`)
		if err := m.syncer.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		keys, _ := m.syncer.Store.Keys(ctx)
		if len(keys) != 1 || keys[0].AccountRef != m.ref(t) {
			t.Errorf("keys after the sweep: %v", keys)
		}
	})
}

// Nothing of a header reaches a log line or an audit row, switch On or not.
func TestMailHeadersReachNoLogOrAudit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.fake.set(func(f *mailFake) { f.unread, f.allRows = 2, 3 })
	m.syncer.Sync(ctx)
	m.syncer.SetMailSwitch(ctx, false)
	sink := string(m.logs.Bytes()) + string(dumpAll(t, m.oauthEnv))
	for _, bad := range []string{plantedAddr, "pat.planted", plantedSubj, plantedName, "snippet"} {
		if strings.Contains(sink, bad) {
			t.Errorf("%q reached a log or audit sink", bad)
		}
	}
}
