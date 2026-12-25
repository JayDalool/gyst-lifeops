package handlers

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

// GYST-308: the Secretary's mail section is wired from the stored count only,
// only while the company account is connected and no permission is missing, and
// building and using it never calls Zoho. Every value is made up.

func addZohoAccount(t *testing.T, f *secFixture, oc *services.OAuthConnector) string {
	t.Helper()
	ctx := context.Background()
	svc := f.env.Svc
	ref, _ := services.NewAccountRef()
	if err := svc.Repo.InsertAccount(ctx, services.IntegrationZohoMail, ref, services.LabelCompany, clock.FormatInstant(svc.Now())); err != nil {
		t.Fatal(err)
	}
	if err := svc.Gate.Store.Store(ctx, services.StoreInput{Integration: services.IntegrationZohoMail, Kind: services.CredentialKindOAuthRefresh,
		Account: ref, ScopeProfile: oc.Providers[services.IntegrationZohoMail].ScopeProfile, Secret: sealbox.NewSecret([]byte("fictional-refresh-credential-0002"))}); err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestSecretaryMailIsWiredFromTheStoredCountOnly(t *testing.T) {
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
	store := repository.NewMailStore(sdb)
	svc := f.env.Svc
	req := httptest.NewRequest(http.MethodPost, "/assistant", nil)
	wire := func() secretary.Deps {
		var d secretary.Deps
		f.h.wireConnected(req, &d, "")
		return d
	}

	// No sync database, then a syncer with no account: no mail slot.
	if d := wire(); d.Mail != nil || d.Syncers != nil {
		t.Fatalf("no syncer: %+v", d)
	}
	f.h.Mail = services.NewZohoMailSyncer(oc, store)
	if d := wire(); d.Mail != nil || d.Syncers != nil {
		t.Fatalf("no account: %+v", d)
	}
	ref := addZohoAccount(t, f, oc)
	if err := store.ReplaceCount(ctx, services.IntegrationZohoMail, ref, 1000, true, svc.Now().Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A count of another ref is never shown.
	if err := store.ReplaceCount(ctx, services.IntegrationZohoMail, "an-old-ref", 3, false, svc.Now()); err != nil {
		t.Fatal(err)
	}

	d := wire()
	slot := d.Syncers[secretary.SourceMail]
	if d.Mail == nil || slot.Connected == nil || slot.Sync != nil {
		t.Fatalf("connected: %+v", d)
	}
	u, err := d.Mail.Unread(ctx)
	if err != nil || !u.Synced || u.Count != 1000 || !u.More {
		t.Fatalf("unread %+v %v", u, err)
	}
	// The brief says 1000+ and no provider request leaves for any host.
	d.Service, d.Health = svc, secretarytest.FakeHealth{}
	cat, err := secretary.New(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range cat.Tools() {
		if tool.Name == "get_day_brief" {
			out, err := tool.Run(ctx, []byte(`{}`))
			if err != nil || !strings.Contains(out, `"unread":"1000+"`) || strings.Contains(out, "refresh-credential") {
				t.Errorf("brief: %v %s", err, out)
			}
		}
	}
	cat.Wait()
	if n := net.calls.Load(); n != 0 {
		t.Errorf("%d provider requests during a turn", n)
	}

	// A missing permission: no mail slot, and the accounts list says reconnect.
	if err := svc.Repo.SetAccountStatus(ctx, services.IntegrationZohoMail, ref, "scope_missing", "scope_missing", clock.FormatInstant(svc.Now())); err != nil {
		t.Fatal(err)
	}
	d = wire()
	if d.Mail != nil {
		t.Error("a missing permission still has a reader")
	}
	got, err := d.Accounts.Accounts(ctx, services.IntegrationZohoMail)
	if err != nil || len(got) != 1 || got[0].Label != "company" || got[0].State != secretary.AccountReconnect {
		t.Errorf("accounts with a missing permission: %v %v", got, err)
	}
	d.Service, d.Health = svc, secretarytest.FakeHealth{}
	cat, err = secretary.New(d)
	if err != nil {
		t.Fatal(err)
	}
	out, err := secretarytest.Run(t, cat, "get_day_brief", `{}`)
	if err != nil || !strings.Contains(out, `"unread":null`) || strings.Contains(out, `"unread":0`) {
		t.Errorf("brief with a missing permission: %v %s", err, out)
	}
	cat.Wait()

	// Revoked: no reader, accounts say off.
	if err := svc.Repo.SetAccountStatus(ctx, services.IntegrationZohoMail, ref, "ok", "", clock.FormatInstant(svc.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Gate.Revoke(ctx, services.IntegrationZohoMail); err != nil {
		t.Fatal(err)
	}
	d = wire()
	if d.Mail != nil {
		t.Error("a revoked grant still has a reader")
	}
	if got, _ := d.Accounts.Accounts(ctx, services.IntegrationZohoMail); len(got) != 1 || got[0].State != secretary.AccountOff {
		t.Errorf("accounts after a revoke: %v", got)
	}
}

func TestAccountTextForAMissingPermission(t *testing.T) {
	const want = "A permission is missing. Connect again and allow all of them."
	for _, st := range []services.AccountState{
		{Label: "company", State: "reconnect", ScopeMissing: true},
		{Label: "main", State: "reconnect", ScopeMissing: true},
	} {
		if got := accountText(st); got != want {
			t.Errorf("%s: %q", st.Label, got)
		}
	}
	// The other words are as before.
	for state, text := range map[string]string{"connected": "Connected", "reconnect": "Reconnect needed", "unreachable": "Provider unreachable", "not_connected": "Not connected"} {
		if got := accountText(services.AccountState{Label: "main", State: state}); got != text {
			t.Errorf("%s: %q", state, got)
		}
	}
}

// The card on the Integrations page says Connect again for a Zoho account whose
// read found a missing permission, and still offers its Connect button.
func TestIntegrationsCardShowsConnectAgainForAMissingPermission(t *testing.T) {
	ctx := context.Background()
	f := connectFixture(t)
	f.saveClient("zoho_mail")
	ref := addZohoAccount(t, f, f.h.OAuth)
	svc := f.env.Svc
	if err := svc.Repo.SetAccountStatus(ctx, services.IntegrationZohoMail, ref, "scope_missing", "scope_missing", clock.FormatInstant(svc.Now())); err != nil {
		t.Fatal(err)
	}
	body := html.UnescapeString(f.do(http.MethodGet, "/settings", nil).Body.String())
	if !strings.Contains(body, "A permission is missing. Connect again and allow all of them.") {
		t.Error("the card does not say a permission is missing")
	}
	if !strings.Contains(body, "Connect company again") {
		t.Error("the card lacks the Connect again button")
	}
	if strings.Contains(body, "scope_missing") {
		t.Error("an internal word reached the page")
	}
}
