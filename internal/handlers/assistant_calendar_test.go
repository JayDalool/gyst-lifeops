package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
	"lifeops-tracker/internal/services"
)

type countingIdP struct{ calls atomic.Int32 }

func (c *countingIdP) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, http.ErrNotSupported
}

// GYST-270: the Secretary's calendar reader and accounts list are wired only from
// stored rows, only when the grant is on and the main account has a saved
// credential, and building and using them never calls Google.
func TestSecretaryCalendarIsWiredOnlyWhenConnected(t *testing.T) {
	ctx := context.Background()
	f := integFixture(t)
	oc, err := services.NewOAuthConnector(f.env.Svc, connectBase, "ca")
	if err != nil {
		t.Fatal(err)
	}
	net := &countingIdP{}
	oc.Next = net
	f.h.OAuth = oc
	sdb, err := db.OpenSync(filepath.Join(t.TempDir(), "sync.db"), filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	store := repository.NewCalendarStore(sdb)
	svc := f.env.Svc
	req := httptest.NewRequest(http.MethodPost, "/assistant", nil)
	wire := func() secretary.Deps {
		var d secretary.Deps
		f.h.wireConnected(req, &d, "")
		return d
	}

	// No sync database: calendar nil, the accounts list still there.
	if d := wire(); d.Calendar != nil || d.Syncers != nil || d.Accounts == nil {
		t.Fatalf("no syncer: %+v", d)
	}
	f.h.Calendar = services.NewCalendarSyncer(oc, store)
	// A syncer but no account: not connected.
	if d := wire(); d.Calendar != nil || d.Syncers != nil {
		t.Fatalf("no account: %+v", d)
	}
	// An account row without a saved credential: still not connected.
	ref, _ := services.NewAccountRef()
	at := clock.FormatInstant(svc.Now())
	if err := svc.Repo.InsertAccount(ctx, services.IntegrationGoogleCalendar, ref, services.LabelMain, at); err != nil {
		t.Fatal(err)
	}
	if d := wire(); d.Calendar != nil {
		t.Fatal("a row with no credential wired the calendar")
	}
	if err := svc.Gate.Store.Store(ctx, services.StoreInput{Integration: services.IntegrationGoogleCalendar, Kind: services.CredentialKindOAuthRefresh,
		Account: ref, ScopeProfile: oc.Providers[services.IntegrationGoogleCalendar].ScopeProfile, Secret: sealbox.NewSecret([]byte("fictional-refresh-credential-0001"))}); err != nil {
		t.Fatal(err)
	}
	day, _ := secretary.ResolveDate("today", svc.Clock)
	noon := day.Time().Add(14 * time.Hour)
	rows := []repository.CalendarRow{{ID: "e1", Start: noon, End: noon.Add(time.Hour), Busy: true, Title: "Fictional lunch"}}
	if err := store.ReplaceWindow(ctx, services.IntegrationGoogleCalendar, ref, rows, svc.Now().Add(-3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Rows of another ref are never shown.
	if err := store.ReplaceWindow(ctx, services.IntegrationGoogleCalendar, "an-old-ref", []repository.CalendarRow{{ID: "x", Start: noon, End: noon.Add(time.Hour), Title: "Old account"}}, svc.Now()); err != nil {
		t.Fatal(err)
	}

	d := wire()
	if d.Calendar == nil || d.Syncers[secretary.SourceCalendar].Connected == nil || d.Syncers[secretary.SourceCalendar].Sync != nil {
		t.Fatalf("connected: %+v", d)
	}
	snap, err := d.Calendar.Events(day)
	if err != nil || len(snap.Events) != 1 || snap.Events[0].Title != "Fictional lunch" || !snap.SyncedAt.Equal(svc.Now().Add(-3*time.Minute)) {
		t.Fatalf("events %+v %v", snap, err)
	}
	got, err := d.Accounts.Accounts(ctx, services.IntegrationGoogleCalendar)
	if err != nil || len(got) != 1 || got[0].Label != "main" || got[0].State != "connected" {
		t.Errorf("accounts %v %v", got, err)
	}
	if mail, _ := d.Accounts.Accounts(ctx, services.IntegrationGoogleMail); len(mail) != 0 {
		t.Errorf("mail accounts %v", mail)
	}
	// A whole catalogue over these deps, a brief and the accounts tool: no request
	// leaves for any host.
	d.Service, d.Health = svc, secretarytest.FakeHealth{}
	cat, err := secretary.New(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range cat.Tools() {
		if tool.Name == "get_day_brief" || tool.Name == "get_connected_accounts" {
			out, err := tool.Run(ctx, []byte(`{}`))
			if err != nil || strings.Contains(out, "refresh-credential") {
				t.Errorf("%s: %v %s", tool.Name, err, out)
			}
		}
	}
	cat.Wait()
	if n := net.calls.Load(); n != 0 {
		t.Errorf("%d provider requests during a turn", n)
	}

	// Revoked: the calendar is nil again and the accounts list says off.
	if _, err := svc.Gate.Revoke(ctx, services.IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	d = wire()
	if d.Calendar != nil {
		t.Error("a revoked grant still has a reader")
	}
	if got, _ := d.Accounts.Accounts(ctx, services.IntegrationGoogleCalendar); len(got) != 1 || got[0].State != secretary.AccountOff {
		t.Errorf("accounts after a revoke: %v", got)
	}
}
