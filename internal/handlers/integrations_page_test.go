package handlers

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/spendmeter"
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
	// GYST-290: a grant name such as "google" is public and is on the card by
	// design (also in audit rows, gate rows and logs), so no scan lists it; what
	// must stay off the card is a host, a scope word and any value.
	for _, bad := range []string{"fictional-token-0000000001", "key_id", ".key", "oauth", "scope", "googleapis", "client_secret="} {
		if strings.Contains(card, bad) {
			t.Errorf("page shows %q", bad)
		}
	}

	// GYST-290: with every kind of value behind the card (a saved client pair, a
	// stored refresh token, an account row whose label is an address), the card
	// shows none of them: while the client is saved, and after it is removed.
	planted := leakscan.Planted()
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/client", clientForm(planted[10].Value), oauthPrivateHost); rec.Code != http.StatusSeeOther {
		t.Fatalf("save client = %d", rec.Code)
	}
	acct, err := services.NewAccountRef()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Svc.Gate.Store.Store(t.Context(), services.StoreInput{Integration: "google_calendar", Kind: services.CredentialKindOAuthRefresh,
		Account: acct, ScopeProfile: "google_calendar.v1", Secret: sealbox.NewSecret([]byte(planted[1].Value))}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.DB.Exec(`INSERT INTO integration_connections(integration, account_ref, account_label, display_label, updated_at)
		VALUES ('google_calendar', ?, 'main', 'pat@example.com', '2026-12-01T00:00:00.000000000Z')`, acct); err != nil {
		t.Fatal(err)
	}
	cardOf := func() string {
		b := html.UnescapeString(f.do(http.MethodGet, "/settings", nil).Body.String())
		j := strings.Index(b, `id="integrations"`)
		if j < 0 {
			t.Fatal("no integrations card")
		}
		return b[j : j+strings.Index(b[j:], "</section>")]
	}
	check := func(when string) {
		c := cardOf()
		for _, fd := range leakscan.New(planted).Scan("card", []byte(c)) {
			t.Errorf("%s: %s", when, fd.String())
		}
		for _, absent := range []string{oauthClientID, oauthClientID[:len(oauthClientID)-4], "0123456789", "pat@example.com"} {
			if strings.Contains(c, absent) {
				t.Errorf("%s: card shows %q", when, absent)
			}
		}
	}
	check("client saved")
	if c := cardOf(); !strings.Contains(c, "Google Calendar client") || !strings.Contains(c, "ID ending") {
		t.Fatal("the saved state is not on the card: the check would prove nothing")
	}
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/client/remove", url.Values{"integration": {"google_calendar"}, "password": {testPassword}}, oauthPrivateHost); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove client = %d", rec.Code)
	}
	check("client removed")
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

// ---- K2b: AI sends stop with a revoke and with removing the saved key ----

func blockingMeter(t *testing.T, f *secFixture) (*spendmeter.Meter, *atomic.Int32, chan struct{}) {
	t.Helper()
	var sent atomic.Int32
	started := make(chan struct{}, 8)
	m := &spendmeter.Meter{Ledger: f.ledger, Gate: f.env.Svc.Gate, Next: roundTripperFn(func(r *http.Request) (*http.Response, error) {
		sent.Add(1)
		started <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	return m, &sent, started
}

type roundTripperFn func(*http.Request) (*http.Response, error)

func (f roundTripperFn) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func aiRequest() *http.Request {
	body := `{"model":"claude-sonnet-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(spendmeter.WithLabel(context.Background(), spendmeter.Label{Agent: "coach", Task: "chat"}),
		http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(body))
	return req
}

func TestRevokingAnAIProviderEndsRunningSendsAndRefusesLaterOnes(t *testing.T) {
	f := integFixture(t)
	m, sent, started := blockingMeter(t, f)
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() { _, err := m.RoundTrip(aiRequest()); errs <- err }()
	}
	for i := 0; i < 3; i++ {
		<-started
	}
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	if rec := f.integPost("/settings/integrations/revoke", url.Values{"integration": {"anthropic"}, "password": {testPassword}}, ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke = %d", rec.Code)
	}
	for i := 0; i < 3; i++ {
		select {
		case err := <-errs:
			if err == nil {
				t.Fatal("a running send finished normally")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("a send was still running 3 s after the revoke")
		}
	}
	before := sent.Load()
	for i := 0; i < 20; i++ {
		if _, err := m.RoundTrip(aiRequest()); !errors.Is(err, spendmeter.ErrIntegrationOff) {
			t.Fatalf("later send: %v", err)
		}
	}
	if sent.Load() != before {
		t.Fatal("a send reached the provider after the revoke")
	}
	// Plan review C7: the refused sends reserved nothing.
	var held int
	f.env.DB.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'reserved'`).Scan(&held)
	if held != 0 {
		t.Fatalf("%d reservations left open", held)
	}
}

// Master let 5 more calls go out with a removed key (probe, plan finding 1):
// removing the saved key now cancels a running question.
func TestRemovingTheSavedKeyCancelsARunningSend(t *testing.T) {
	f := integFixture(t)
	if err := f.env.Svc.SaveAISettings(services.AISettingsInput{Provider: services.AIProviderAnthropic, ChatModel: "claude-sonnet-5", APIKey: "fictional-api-key-0000000000000000"}); err != nil {
		t.Fatal(err)
	}
	m, _, started := blockingMeter(t, f)
	done := make(chan error, 1)
	go func() { _, err := m.RoundTrip(aiRequest()); done <- err }()
	<-started
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	rec := f.do(http.MethodPost, "/settings/ai", url.Values{"action": {"remove"}, "provider": {"anthropic"}, "password": {testPassword}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove = %d: %s", rec.Code, rec.Body.String())
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the running send finished normally")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the running send was not cancelled by Remove")
	}
	if _, ok := f.env.Svc.AIEffective(); ok {
		t.Fatal("key still effective")
	}
}
