package handlers

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-201 K3. Fictional values only; the host is made up.

func integFixture(t *testing.T) *secFixture {
	t.Helper()
	f := newSecFixture(t, secText("x"))
	store := &services.CredentialStore{Repo: f.env.Svc.Repo, Dir: t.TempDir() + "/credentials"}
	m, err := services.NewIntegrations(f.env.Svc.Repo, store, services.GatedIntegrations...)
	if err != nil {
		t.Fatal(err)
	}
	m.Actor = repository.AuditEvent{ActorType: services.AuditActorSystem, ActorRef: "system:test", Ingress: services.AuditIngressInternal}
	if _, err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.env.Svc.Gate = m
	f.env.Svc.ProviderCreds.GitHubToken = "fictional-token-0000000001"
	return f
}

func (f *secFixture) integPost(path string, form url.Values, host string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, path, form, func(r *http.Request) {
		if host != "" {
			r.Host = host
		}
	})
}

func TestIntegrationsCardListsStatesWithoutSecrets(t *testing.T) {
	f := integFixture(t)
	rec := f.do(http.MethodGet, "/settings", nil)
	body := html.UnescapeString(rec.Body.String())
	for _, want := range []string{`id="integrations"`, "GitHub", "Set on the server", "Hevy", "Not set", "Revoke GitHub"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	i := strings.Index(body, `id="integrations"`)
	card := body[i : i+strings.Index(body[i:], "</section>")]
	for _, bad := range []string{"fictional-token-0000000001", "key_id", ".key", "oauth", "scope", "google"} {
		if strings.Contains(card, bad) {
			t.Errorf("page shows %q", bad)
		}
	}
}

func TestRevokeNeedsPasswordSameOriginAndPost(t *testing.T) {
	f := integFixture(t)
	good := url.Values{"integration": {"github"}, "password": {testPassword}}
	for _, pw := range []string{"", "nope"} {
		f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
		if rec := f.integPost("/settings/integrations/revoke", url.Values{"integration": {"github"}, "password": {pw}}, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("password %q = %d", pw, rec.Code)
		}
	}
	if f.env.Svc.Gate.Allowed(t.Context(), "github") != nil {
		t.Fatal("revoked without the password")
	}
	rec := f.do(http.MethodPost, "/settings/integrations/revoke", good, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site = %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/settings/integrations/revoke", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	if rec := f.integPost("/settings/integrations/revoke", url.Values{"integration": {"nope"}, "password": {testPassword}}, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown integration = %d", rec.Code)
	}
	if f.env.Svc.Gate.Allowed(t.Context(), "github") != nil {
		t.Fatal("a refused request changed the gate")
	}
}

func TestRevokeAndTurnOnEndToEnd(t *testing.T) {
	f := integFixture(t)
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	if rec := f.integPost("/settings/integrations/revoke", url.Values{"integration": {"github"}, "password": {testPassword}}, ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke = %d: %s", rec.Code, rec.Body.String())
	}
	if f.env.Svc.Gate.Allowed(t.Context(), "github") == nil {
		t.Fatal("still allowed")
	}
	if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'credential.revoked' AND target_ref = 'credential:github'`); n != 1 {
		t.Fatalf("%d revoke audit rows", n)
	}
	body := html.UnescapeString(f.do(http.MethodGet, "/settings?integrations=revoked", nil).Body.String())
	for _, want := range []string{"Switched off", "Turn on GitHub", "Requests of that integration are stopped"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// Turn on is refused on a public address, allowed on the private one.
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	if rec := f.integPost("/settings/integrations/on", url.Values{"integration": {"github"}, "password": {testPassword}}, "gyst.example.test"); rec.Code != http.StatusForbidden {
		t.Fatalf("turn on from a public address = %d", rec.Code)
	}
	if rec := f.integPost("/settings/integrations/on", url.Values{"integration": {"github"}, "password": {testPassword}}, "box.tail1234.ts.net"); rec.Code != http.StatusSeeOther {
		t.Fatalf("turn on = %d: %s", rec.Code, rec.Body.String())
	}
	if f.env.Svc.Gate.Allowed(t.Context(), "github") != nil {
		t.Fatal("not allowed after turn on")
	}
}
