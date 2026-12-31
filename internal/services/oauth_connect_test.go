package services

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/repository"
)

// GYST-291 C1a. Fictional addresses and ids only (leakscan class 11).

const (
	addrA = "pat.one@leakscan-only.test"
	addrB = "pat.two@leakscan-only.test"
)

func planted() string { return leakscan.Planted()[11].Value }

func codeOf(err error) string {
	var oe *OAuthError
	if errors.As(err, &oe) {
		return oe.Code
	}
	if err == nil {
		return "ok"
	}
	return "other:" + err.Error()
}

// c1: the registry holds the exact scopes, and refuses a send scope.
func TestRegistryHoldsTheExactScopesAndRefusesSendScopes(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	reg, err := NewOAuthRegistry("ca")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		IntegrationGoogleCalendar: {"https://www.googleapis.com/auth/calendar.events", "https://www.googleapis.com/auth/calendar.calendarlist.readonly"},
		IntegrationGoogleMail:     {"https://www.googleapis.com/auth/gmail.readonly"},
		IntegrationZohoMail:       {"ZohoMail.messages.CREATE", "ZohoMail.accounts.READ", "ZohoMail.messages.READ", "ZohoMail.folders.READ"},
	}
	for grant, scopes := range want {
		p := reg[grant]
		if !p.ScopesEqual(scopes) || len(p.Scopes) != len(scopes) {
			t.Errorf("%s scopes = %v", grant, p.Scopes)
		}
	}
	if len(reg[IntegrationZohoMail].ScopeParam) != 1 || strings.Count(reg[IntegrationZohoMail].ScopeParam[0], ",") != 3 {
		t.Errorf("zoho scope is not one comma-joined element: %v", reg[IntegrationZohoMail].ScopeParam)
	}
	env := newOAuthEnv(t)
	for _, grant := range OAuthGrants {
		label := reg[grant].Labels[0]
		to, err := env.oc.Start(context.Background(), StartInput{Grant: grant, Label: label, SessionHash: testSession})
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(to)
		q := u.Query()
		for _, bad := range []string{"include_granted_scopes", "openid"} {
			if strings.Contains(to, bad) {
				t.Errorf("%s consent URL holds %s", grant, bad)
			}
		}
		scope := q.Get("scope")
		if grant == IntegrationZohoMail {
			if scope != strings.Join(want[grant], ",") {
				t.Errorf("zoho consent scope = %q", scope)
			}
		} else if scope != strings.Join(want[grant], " ") {
			t.Errorf("%s consent scope = %q", grant, scope)
		}
		if strings.Contains(scope, "email") && !strings.Contains(scope, "gmail") {
			t.Errorf("%s asks for an email scope", grant)
		}
		if grant != IntegrationZohoMail && (q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "") {
			t.Errorf("%s has no PKCE S256", grant)
		}
		if q.Get("redirect_uri") != testBase+reg[grant].CallbackPath {
			t.Errorf("%s redirect_uri = %q", grant, q.Get("redirect_uri"))
		}
	}
	// A registry holding a send scope fails validation, so start stops.
	for _, bad := range []string{"https://www.googleapis.com/auth/gmail.send", "https://www.googleapis.com/auth/gmail.compose",
		"https://www.googleapis.com/auth/gmail.modify", "https://mail.google.com/", "ZohoMail.messages.ALL", "openid", "email"} {
		p := reg[IntegrationGoogleMail]
		p.Scopes = append(append([]string{}, p.Scopes...), bad)
		if p.Validate() == nil {
			t.Errorf("a registry holding %q validated", bad)
		}
	}
	// The one Zoho send scope is not allowed on any other grant.
	p := reg[IntegrationGoogleMail]
	p.Scopes = []string{"ZohoMail.messages.CREATE"}
	if p.Validate() == nil {
		t.Error("ZohoMail.messages.CREATE validated on a Google grant")
	}
}

// c1: redirect URI, state, PKCE.
func TestRedirectIsByteForByteAndStateIsSingleUse(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	ctx := context.Background()
	state, p := env.start(t, IntegrationGoogleMail, LabelMain)
	env.idp.codes["c-1"] = addrA
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, state, "c-1")); err != nil {
		t.Fatal(err)
	}
	if env.idp.lastRedir != testBase+"/integrations/google/callback" {
		t.Errorf("exchange redirect_uri = %q", env.idp.lastRedir)
	}
	if env.idp.lastVerif == "" {
		t.Error("the exchange carried no PKCE verifier")
	}
	// The verifier is the one whose S256 challenge the consent URL carried.
	to, _ := env.oc.Start(ctx, StartInput{Grant: IntegrationGoogleMail, Label: LabelSecond, SessionHash: testSession})
	u, _ := url.Parse(to)
	rec, ok := env.oc.States.Take(u.Query().Get("state"))
	if !ok || challengeOf(rec.Verifier) != u.Query().Get("code_challenge") {
		t.Error("consent challenge is not the S256 of the stored verifier")
	}

	// Reuse of a used state, an unknown state and another session's state.
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, state, "c-1")); codeOf(err) != CodeStateInvalid {
		t.Errorf("reused state = %v", err)
	}
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, "nope", "c-1")); codeOf(err) != CodeStateInvalid {
		t.Errorf("unknown state = %v", err)
	}
	other, _ := env.start(t, IntegrationGoogleMail, LabelSecond)
	in := env.callbackIn(p, other, "c-1")
	in.SessionHash = "another-session"
	if _, err := env.oc.Callback(ctx, in); codeOf(err) != CodeStateInvalid {
		t.Errorf("other-session state = %v", err)
	}
	// ... and the failed callback used the state up.
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, other, "c-1")); codeOf(err) != CodeStateInvalid {
		t.Errorf("state after a refused callback = %v", err)
	}
	// Another provider path: a Google state on the Zoho callback.
	g, _ := env.start(t, IntegrationGoogleMail, LabelSecond)
	zp := env.oc.Providers[IntegrationZohoMail]
	if _, err := env.oc.Callback(ctx, env.callbackIn(zp, g, "c-1")); codeOf(err) != CodeStateInvalid {
		t.Errorf("other-provider state = %v", err)
	}
	// Expiry: valid at exactly 10 minutes, gone at 10 minutes and 1 second.
	exp, _ := env.start(t, IntegrationGoogleMail, LabelSecond)
	env.now = env.now.Add(10*time.Minute + time.Second)
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, exp, "c-1")); codeOf(err) != CodeStateInvalid {
		t.Errorf("expired state = %v", err)
	}
	edge, _ := env.start(t, IntegrationGoogleMail, LabelSecond)
	env.now = env.now.Add(10 * time.Minute)
	env.idp.codes["c-2"] = addrB
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, edge, "c-2")); err != nil {
		t.Errorf("state at exactly 10 minutes = %v", err)
	}
	// The 17th record drops the oldest.
	first, _ := env.start(t, IntegrationGoogleMail, LabelSecond)
	for i := 0; i < 16; i++ {
		env.start(t, IntegrationGoogleMail, LabelSecond)
	}
	if env.oc.States.Len() != 16 {
		t.Errorf("%d state records held", env.oc.States.Len())
	}
	if _, err := env.oc.Callback(ctx, env.callbackIn(p, first, "c-2")); codeOf(err) != CodeStateInvalid {
		t.Errorf("the oldest of 17 states = %v", err)
	}
	// A label the grant does not accept is refused before any state is made.
	before := env.oc.States.Len()
	for _, c := range []struct{ grant, label string }{{IntegrationGoogleMail, "company"}, {IntegrationZohoMail, "main"}, {IntegrationGoogleMail, "third"}, {"github", "main"}} {
		if _, err := env.oc.Start(ctx, StartInput{Grant: c.grant, Label: c.label, SessionHash: testSession}); codeOf(err) != CodeBadAccount {
			t.Errorf("%s/%s start = %v", c.grant, c.label, err)
		}
	}
	if env.oc.States.Len() != before {
		t.Error("a refused start made a state record")
	}
}

// c1: the token client allows one operation only.
func TestTokenClientRefusesOtherHostsPathsMethodsAndRedirects(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	p := env.oc.Providers[IntegrationGoogleMail]
	c := env.oc.tokenClient(p)
	for _, tc := range []struct{ method, url string }{
		{"GET", p.TokenURL}, {"POST", "https://evil.example/token"}, {"POST", "https://oauth2.googleapis.com/other"},
		{"POST", p.TokenURL + "?x=1"}, {"POST", "http://oauth2.googleapis.com/token"}, {"POST", "https://user@oauth2.googleapis.com/token"},
	} {
		req, _ := http.NewRequest(tc.method, tc.url, strings.NewReader("a=b"))
		if resp, err := c.Do(req); err == nil {
			resp.Body.Close()
			t.Errorf("%s %s was allowed", tc.method, tc.url)
		}
	}
	if c.Timeout != 15*time.Second {
		t.Errorf("timeout = %v", c.Timeout)
	}
	if c.CheckRedirect == nil || c.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Error("redirects are not refused")
	}
	// A client gate that is off ends the call before it leaves.
	if _, err := env.gate.RevokeAs(context.Background(), ClientGate(IntegrationGoogleMail), env.gate.Actor); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", p.TokenURL, strings.NewReader("a=b"))
	if resp, err := c.Do(req); err == nil {
		resp.Body.Close()
		t.Error("the token call left with its client gate off")
	}
}

func TestTokenAnswerOverOneMebibyteIsRefused(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	state, p := env.start(t, IntegrationGoogleMail, LabelMain)
	env.idp.codes["c-1"] = addrA
	env.idp.huge = true
	if _, err := env.oc.Callback(context.Background(), env.callbackIn(p, state, "c-1")); codeOf(err) != CodeExchangeFailed {
		t.Errorf("oversize answer = %v", err)
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_connections WHERE account_ref <> ''`) != 0 {
		t.Error("an oversize answer stored an account")
	}
}

// c1 callback refusals: nothing is stored.
func TestCallbackRefusalsStoreNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name  string
		grant string
		label string
		want  string
		set   func(env *oauthEnv, in *CallbackInput)
	}{
		{"denied by the owner", IntegrationGoogleMail, LabelMain, CodeDenied, func(_ *oauthEnv, in *CallbackInput) { in.ProviderError = "access_denied" }},
		{"another provider error", IntegrationGoogleMail, LabelMain, CodeDenied, func(_ *oauthEnv, in *CallbackInput) { in.ProviderError = "server_error" }},
		{"zoho accounts-server missing", IntegrationZohoMail, LabelCompany, CodeExchangeFailed, func(_ *oauthEnv, in *CallbackInput) { in.AccountsServer = "" }},
		{"zoho accounts-server wrong", IntegrationZohoMail, LabelCompany, CodeExchangeFailed, func(_ *oauthEnv, in *CallbackInput) { in.AccountsServer = "https://accounts.zoho.com" }},
		{"fewer scopes granted", IntegrationGoogleCalendar, LabelMain, CodeScopeMismatch, func(env *oauthEnv, _ *CallbackInput) {
			env.idp.scope = "https://www.googleapis.com/auth/calendar.events"
		}},
		{"more scopes granted", IntegrationGoogleMail, LabelMain, CodeScopeMismatch, func(env *oauthEnv, _ *CallbackInput) {
			env.idp.scope = scopesGoogleMail[0] + " https://www.googleapis.com/auth/gmail.send"
		}},
		{"no refresh credential in the answer", IntegrationGoogleMail, LabelMain, CodeTokenIncomplete, func(env *oauthEnv, _ *CallbackInput) { env.idp.noRefresh = true }},
		{"no access credential in the answer", IntegrationGoogleMail, LabelMain, CodeTokenIncomplete, func(env *oauthEnv, _ *CallbackInput) { env.idp.noAccess = true }},
		{"zoho: no refresh credential, scope field absent", IntegrationZohoMail, LabelCompany, CodeTokenIncomplete, func(env *oauthEnv, _ *CallbackInput) { env.idp.noRefresh, env.idp.omitScope = true, true }},
		{"zoho: no access credential, scope field absent", IntegrationZohoMail, LabelCompany, CodeTokenIncomplete, func(env *oauthEnv, _ *CallbackInput) { env.idp.noAccess, env.idp.omitScope = true, true }},
		{"google: scope field absent", IntegrationGoogleMail, LabelMain, CodeScopeUnreported, func(env *oauthEnv, _ *CallbackInput) { env.idp.omitScope = true }},
		{"google calendar: scope field absent", IntegrationGoogleCalendar, LabelMain, CodeScopeUnreported, func(env *oauthEnv, _ *CallbackInput) { env.idp.omitScope = true }},
		{"zoho: scope present but empty", IntegrationZohoMail, LabelCompany, CodeScopeMismatch, func(env *oauthEnv, _ *CallbackInput) { env.idp.emptyScope = true }},
		{"google: scope present but empty", IntegrationGoogleMail, LabelMain, CodeScopeMismatch, func(env *oauthEnv, _ *CallbackInput) { env.idp.emptyScope = true }},
		{"zoho: scope absent and the accounts read fails (401)", IntegrationZohoMail, LabelCompany, CodeScopeUnreported, func(env *oauthEnv, _ *CallbackInput) { env.idp.omitScope, env.idp.probeStatus = true, 401 }},
		{"zoho: scope absent and the accounts read fails (5xx)", IntegrationZohoMail, LabelCompany, CodeScopeUnreported, func(env *oauthEnv, _ *CallbackInput) { env.idp.omitScope, env.idp.probeStatus = true, 503 }},
		{"zoho: scope absent and no accountId", IntegrationZohoMail, LabelCompany, CodeScopeUnreported, func(env *oauthEnv, _ *CallbackInput) { env.idp.omitScope, env.idp.probeNoID = true, true }},
		{"zoho: scope absent and the consent URL carried other scopes", IntegrationZohoMail, LabelCompany, CodeScopeUnreported, func(env *oauthEnv, _ *CallbackInput) {
			env.idp.omitScope = true
			p := env.oc.Providers[IntegrationZohoMail]
			p.ScopeParam = []string{"ZohoMail.accounts.READ"}
			env.oc.Providers[IntegrationZohoMail] = p
		}},
		{"zoho accounts read fails (401)", IntegrationZohoMail, LabelCompany, CodeProbeFailed, func(env *oauthEnv, _ *CallbackInput) { env.idp.probeStatus = 401 }},
		{"zoho accounts read fails (5xx)", IntegrationZohoMail, LabelCompany, CodeProbeFailed, func(env *oauthEnv, _ *CallbackInput) { env.idp.probeStatus = 503 }},
		{"the provider refuses the code", IntegrationGoogleMail, LabelMain, CodeExchangeFailed, func(env *oauthEnv, _ *CallbackInput) { env.idp.tokenStatus, env.idp.tokenErr = 400, "invalid_grant" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newOAuthEnv(t)
			state, p := env.start(t, tc.grant, tc.label)
			env.idp.codes["c-1"] = addrA
			in := env.callbackIn(p, state, "c-1")
			tc.set(env, &in)
			before := env.snapshot(t)
			_, err := env.oc.Callback(ctx, in)
			if codeOf(err) != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
			if env.snapshot(t) != before {
				t.Error("a refused callback changed a row or a file")
			}
			if env.count(t, `SELECT COUNT(*) FROM integration_credentials WHERE kind = 'oauth_refresh'`) != 0 {
				t.Error("a refused callback stored a credential")
			}
		})
	}
}

// c2: two accounts on one integration, and the duplicate check runs first.
func TestTwoAccountsAndTheDuplicateCheckRunsFirst(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); err != nil {
		t.Fatal(err)
	}
	if n := env.count(t, `SELECT COUNT(*) FROM integration_connections WHERE integration = 'google_mail' AND account_ref <> ''`); n != 2 {
		t.Fatalf("%d account rows", n)
	}
	if n := env.count(t, `SELECT COUNT(DISTINCT account_ref) FROM integration_credentials WHERE integration = 'google_mail' AND state = 'active' AND length(account_ref) = 32`); n != 2 {
		t.Fatalf("%d distinct refs on active credentials", n)
	}
	keys, _ := env.store.KeyFilesOf(IntegrationGoogleMail)
	if len(keys) != 2 {
		t.Fatalf("%d key files", len(keys))
	}

	// The same identity again: other letter case, stray spaces. Nothing changes.
	if err := env.oc.Disconnect(context.Background(), IntegrationGoogleMail, LabelSecond, actorFor()); err != nil {
		t.Fatal(err)
	}
	before := env.snapshot(t)
	for _, same := range []string{addrA, strings.ToUpper(addrA), "  " + addrA + " "} {
		if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, same); codeOf(err) != CodeDuplicate {
			t.Errorf("same identity %q = %v", same, err)
		}
		if env.snapshot(t) != before {
			t.Fatalf("a duplicate refusal changed a row or file (%q)", same)
		}
	}
	// The same Google account on google_calendar is a different grant.
	if err := env.connectAs(t, IntegrationGoogleCalendar, LabelMain, addrA); err != nil {
		t.Fatalf("same identity on another grant: %v", err)
	}
	a, _ := env.repo.GetAccountByLabel(context.Background(), IntegrationGoogleMail, LabelMain)
	b, _ := env.repo.GetAccountByLabel(context.Background(), IntegrationGoogleCalendar, LabelMain)
	if a.ExternalRef == b.ExternalRef || !strings.HasPrefix(a.ExternalRef, "h1:") {
		t.Errorf("external refs %q and %q", a.ExternalRef, b.ExternalRef)
	}
	// On Zoho, an account id whose HMAC another row holds is refused the same way.
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, "1000123456"); err != nil {
		t.Fatal(err)
	}
	co, _ := env.repo.GetAccountByLabel(context.Background(), IntegrationZohoMail, LabelCompany)
	other := "0123456789abcdef0123456789abcdef"
	if err := env.repo.InsertAccount(context.Background(), IntegrationZohoMail, other, "second", "2026-12-01T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	if err := env.repo.DeleteAccount(context.Background(), IntegrationZohoMail, co.AccountRef); err != nil {
		t.Fatal(err)
	}
	if err := env.repo.SetAccountConnected(context.Background(), IntegrationZohoMail, other, co.ExternalRef, "", "2026-12-01T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	before = env.snapshot(t)
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, "1000123456"); codeOf(err) != CodeDuplicate {
		t.Errorf("zoho duplicate = %v", err)
	}
	if env.snapshot(t) != before {
		t.Error("a zoho duplicate refusal changed a row or file")
	}
}

// c2: callbacks for two labels with one identity at once: exactly one connects.
func TestOneIdentityOnTwoLabelsAtOnceConnectsOnce(t *testing.T) {
	t.Parallel()
	for round := 0; round < 10; round++ {
		env := newOAuthEnv(t)
		ctx := context.Background()
		s1, p := env.start(t, IntegrationGoogleMail, LabelMain)
		s2, _ := env.start(t, IntegrationGoogleMail, LabelSecond)
		env.idp.codes["c-1"], env.idp.codes["c-2"] = addrA, addrA
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, 2)
		for i, st := range []struct{ state, code string }{{s1, "c-1"}, {s2, "c-2"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = env.oc.Callback(ctx, env.callbackIn(p, st.state, st.code))
			}()
		}
		close(start)
		wg.Wait()
		ok, dup := 0, 0
		for _, err := range errs {
			switch codeOf(err) {
			case "ok":
				ok++
			case CodeDuplicate:
				dup++
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if ok != 1 || dup != 1 {
			t.Fatalf("round %d: %d connected, %d duplicate", round, ok, dup)
		}
		if n := env.count(t, `SELECT COUNT(*) FROM integration_connections WHERE account_ref <> ''`); n != 1 {
			t.Fatalf("round %d: %d account rows", round, n)
		}
	}
}

// rule (d): the match file.
func TestMatchFileIsMadeOnceSurvivesRevokeAndDisconnectAndIsChecked(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	ctx := context.Background()
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	mp := env.store.matchPath(IntegrationGoogleMail)
	fi, err := os.Lstat(mp)
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != 32 || !fi.Mode().IsRegular() {
		t.Fatalf("match file: %v %v", fi, err)
	}
	first, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	// The sweep neither lists nor deletes it, and a revoke leaves it.
	rep, err := env.store.Sweep(ctx)
	if err != nil || len(rep.Orphans)+len(rep.Deleted) != 0 {
		t.Fatalf("sweep %+v %v", rep, err)
	}
	if _, err := env.gate.RevokeAs(ctx, IntegrationGoogleMail, env.gate.Actor); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(mp); err != nil {
		t.Fatal("a revoke deleted the match file")
	}
	if err := env.gate.TurnOnAs(ctx, IntegrationGoogleMail, env.gate.Actor); err != nil {
		t.Fatal(err)
	}
	if err := env.oc.Disconnect(ctx, IntegrationGoogleMail, LabelMain, actorFor()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(mp); err != nil {
		t.Fatal("a Disconnect deleted the match file")
	}
	// After a restart (a new connector on the same folder) the same identity
	// gives the same external_ref.
	restarted, err := NewOAuthConnector(env.svc, testBase, "ca")
	if err != nil {
		t.Fatal(err)
	}
	restarted.Next, restarted.Logger, restarted.States, restarted.Providers = env.oc.Next, env.oc.Logger, env.oc.States, env.oc.Providers
	env.oc = restarted // a new process: no memory of the old connector
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	again, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if again.ExternalRef != first.ExternalRef {
		t.Error("the same identity gave another external_ref")
	}
	// Removed while a row holds an external_ref: refused, nothing changes.
	if err := os.Remove(mp); err != nil {
		t.Fatal(err)
	}
	before := env.snapshot(t)
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); codeOf(err) != CodeMatchUnavailable {
		t.Errorf("missing match file = %v", err)
	}
	if env.snapshot(t) != before {
		t.Error("a refused connect changed something")
	}
	if _, err := os.Lstat(mp); err == nil {
		t.Error("the match file was silently made again")
	}
	// A linked, loose or wrong-size file is refused too.
	target := env.dir + "/elsewhere"
	if err := os.WriteFile(target, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, mk := range map[string]func() error{
		"link":      func() error { return os.Symlink(target, mp) },
		"loose":     func() error { return os.WriteFile(mp, make32(), 0o644) },
		"wrongsize": func() error { return os.WriteFile(mp, []byte("short"), 0o600) },
	} {
		_ = os.Remove(mp)
		if err := mk(); err != nil {
			t.Fatal(err)
		}
		if name == "loose" {
			if err := os.Chmod(mp, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); codeOf(err) != CodeMatchUnavailable {
			t.Errorf("%s match file = %v", name, err)
		}
	}
}

func make32() []byte { return []byte("0123456789abcdef0123456789abcdef") }

// rule (a), reviewer test 1: Grant off, Turn on, reconnect keeps the ref.
func TestGrantOffTurnOnReconnectKeepsTheRef(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	ctx := context.Background()
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); err != nil {
		t.Fatal(err)
	}
	m1, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	s1, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond)
	rowsBefore := env.count(t, `SELECT COUNT(*) FROM integration_credentials`)
	if _, err := env.gate.RevokeAs(ctx, IntegrationGoogleMail, env.gate.Actor); err != nil {
		t.Fatal(err)
	}
	if err := env.gate.TurnOnAs(ctx, IntegrationGoogleMail, env.gate.Actor); err != nil {
		t.Fatal(err)
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_credentials WHERE integration = 'google_mail' AND state = 'active'`) != 0 {
		t.Fatal("a grant off left an active credential")
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	m2, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if m2.AccountRef != m1.AccountRef {
		t.Error("the ref changed across grant off and turn on")
	}
	if n := env.count(t, `SELECT COUNT(*) FROM integration_credentials WHERE integration = 'google_mail' AND state = 'active' AND account_ref = ?`, m1.AccountRef); n != 1 {
		t.Errorf("%d active credential rows on the kept ref", n)
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_credentials`) != rowsBefore+1 {
		t.Error("the credential row count did not rise by exactly one")
	}
	if s2, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond); s2.AccountRef != s1.AccountRef {
		t.Error("second's ref changed")
	}
}

// rule (a): reconnect on a live row, same and different identity, and a
// Disconnect then a new connect makes a new ref.
func TestReconnectReusesTheRefAndDisconnectMakesANewOne(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	ctx := context.Background()
	for _, who := range []string{addrA} {
		if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, who); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); err != nil {
		t.Fatal(err)
	}
	m1, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	s1, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond)
	old, _ := env.repo.GetActiveCredential(ctx, IntegrationGoogleMail, CredentialKindOAuthRefresh, m1.AccountRef)
	rows := env.count(t, `SELECT COUNT(*) FROM integration_credentials`)
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	m2, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if m2.AccountRef != m1.AccountRef {
		t.Error("a reconnect changed the ref")
	}
	cur, _ := env.repo.GetActiveCredential(ctx, IntegrationGoogleMail, CredentialKindOAuthRefresh, m1.AccountRef)
	if cur.UID == old.UID {
		t.Error("the credential row was not replaced")
	}
	if got, _ := env.repo.GetCredentialByUID(ctx, old.UID); got == nil || got.State != "revoked" {
		t.Error("the old credential row is not revoked")
	}
	if _, err := os.Lstat(env.dir + "/" + keyFileName(IntegrationGoogleMail, old.KeyID)); err == nil {
		t.Error("the old sealed file is still there")
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_credentials`) != rows+1 {
		t.Error("the credential row count did not rise by exactly one")
	}
	if s2, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond); s2.AccountRef != s1.AccountRef || s2.ExternalRef != s1.ExternalRef {
		t.Error("second was touched")
	}
	// A different identity (not second's) on main reuses the ref and replaces external_ref.
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, "pat.three@leakscan-only.test"); err != nil {
		t.Fatal(err)
	}
	m3, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if m3.AccountRef != m1.AccountRef || m3.ExternalRef == m1.ExternalRef {
		t.Error("a new identity on main must keep the ref and replace external_ref")
	}
	// Disconnect, then connect again: a new 32-hex ref.
	if err := env.oc.Disconnect(ctx, IntegrationGoogleMail, LabelSecond, actorFor()); err != nil {
		t.Fatal(err)
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); err != nil {
		t.Fatal(err)
	}
	s3, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond)
	if s3.AccountRef == s1.AccountRef || !accountRefPattern.MatchString(s3.AccountRef) {
		t.Error("a label connected after a Disconnect must get a new ref")
	}
}

// Reviewer test 2: a failed save after a new account row is created.
func TestFailedStoreAfterTheNewRowLeavesNotConnectedAndTheNextConnectReusesTheRef(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	ctx := context.Background()
	// The credential folder turns loose between the row insert and the Store.
	env.oc.afterRowInsert = func() { _ = os.Chmod(env.dir, 0o755) }
	err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA)
	env.oc.afterRowInsert = nil
	if codeOf(err) != CodeStoreFailed {
		t.Fatalf("connect = %v", err)
	}
	row, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if row == nil {
		t.Fatal("no account row was left")
	}
	if row.ExternalRef != "" {
		t.Error("external_ref was set before the credential was stored")
	}
	if n := env.count(t, `SELECT COUNT(*) FROM integration_connections WHERE display_label IS NOT NULL`); n != 0 {
		t.Error("display_label is not NULL")
	}
	if st := env.oc.AccountStates(ctx, IntegrationGoogleMail); len(st) != 1 || st[0].State != "not_connected" {
		t.Errorf("states = %+v", st)
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_credentials WHERE state = 'active' AND kind = 'oauth_refresh'`) != 0 {
		t.Error("a live credential row was left")
	}
	if err := os.Chmod(env.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	again, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if again.AccountRef != row.AccountRef {
		t.Error("the next connect did not reuse the ref")
	}
	if st := env.oc.AccountStates(ctx, IntegrationGoogleMail); st[0].State != "connected" {
		t.Errorf("states = %+v", st)
	}
}

// Reviewer test 3: Disconnect and reconnect together leave no orphan rows.
func TestDisconnectAndReconnectTogetherLeaveNoOrphanRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for round := 0; round < 15; round++ {
		env := newOAuthEnv(t)
		if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
			t.Fatal(err)
		}
		state, p := env.start(t, IntegrationGoogleMail, LabelMain)
		env.idp.codes["c-r"] = addrA
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = env.oc.Callback(ctx, env.callbackIn(p, state, "c-r"))
		}()
		go func() {
			defer wg.Done()
			<-start
			_ = env.oc.Disconnect(ctx, IntegrationGoogleMail, LabelMain, actorFor())
		}()
		close(start)
		wg.Wait()
		// Every live credential row has its account row, and every account row's
		// live credential (if any) belongs to it: no orphan either way.
		if n := env.count(t, `SELECT COUNT(*) FROM integration_credentials c WHERE c.state = 'active' AND c.kind = 'oauth_refresh'
			AND NOT EXISTS (SELECT 1 FROM integration_connections a WHERE a.integration = c.integration AND a.account_ref = c.account_ref)`); n != 0 {
			t.Fatalf("round %d: %d credential rows without an account row", round, n)
		}
		keys, _ := env.store.KeyFilesOf(IntegrationGoogleMail)
		live := env.count(t, `SELECT COUNT(*) FROM integration_credentials WHERE state = 'active' AND kind = 'oauth_refresh'`)
		if len(keys) != live {
			t.Fatalf("round %d: %d key files for %d live rows", round, len(keys), live)
		}
	}
}

// Disconnect ends one account only, and its next request fails.
func TestDisconnectEndsOneAccountAndItsNextRequestFails(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	ctx := context.Background()
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); err != nil {
		t.Fatal(err)
	}
	m, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	s, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond)
	if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, s.AccountRef); err != nil {
		t.Fatal(err)
	}
	g0, _ := env.repo.GetGate(ctx, IntegrationGoogleMail)
	mrow, _ := env.repo.GetActiveCredential(ctx, IntegrationGoogleMail, CredentialKindOAuthRefresh, m.AccountRef)
	if err := env.oc.Disconnect(ctx, IntegrationGoogleMail, LabelSecond, actorFor()); err != nil {
		t.Fatal(err)
	}
	if g1, _ := env.repo.GetGate(ctx, IntegrationGoogleMail); g1.Epoch != g0.Epoch || g1.State != "on" {
		t.Error("Disconnect moved the gate")
	}
	if after, _ := env.repo.GetActiveCredential(ctx, IntegrationGoogleMail, CredentialKindOAuthRefresh, m.AccountRef); after == nil || after.UID != mrow.UID || after.Generation != mrow.Generation {
		t.Error("main's credential row changed")
	}
	if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, s.AccountRef); !errors.Is(err, ErrConnectAgain) {
		t.Errorf("second's next request = %v", err)
	}
	if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef); err != nil {
		t.Errorf("main's next request = %v", err)
	}
	if gone, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond); gone != nil {
		t.Error("second's account row is still there")
	}
}

// Refresh: invalid_grant is "Reconnect" with one refresh row and one call; a 5xx
// is provider_unreachable on that account only; rotation is committed first.
func TestRefreshInvalidGrantUnreachableAndRotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newOAuthEnv(t)
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	if err := env.connectAs(t, IntegrationGoogleMail, LabelSecond, addrB); err != nil {
		t.Fatal(err)
	}
	m, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	s, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond)

	// Rotation: the new refresh credential is committed (generation + 1) before use.
	env.idp.rotate = true
	row0, _ := env.repo.GetActiveCredential(ctx, IntegrationGoogleMail, CredentialKindOAuthRefresh, m.AccountRef)
	if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef); err != nil {
		t.Fatal(err)
	}
	row1, _ := env.repo.GetActiveCredential(ctx, IntegrationGoogleMail, CredentialKindOAuthRefresh, m.AccountRef)
	if row1.Generation != row0.Generation+1 {
		t.Errorf("generation %d -> %d", row0.Generation, row1.Generation)
	}
	env.idp.rotate = false
	calls := env.idp.refreshCall
	if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef); err != nil || env.idp.refreshCall != calls {
		t.Errorf("a second call within the lifetime refreshed again (%v)", err)
	}

	// A 5xx on second: provider_unreachable on that row only.
	env.idp.tokenStatus, env.idp.tokenErr = 503, ""
	if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, s.AccountRef); !errors.Is(err, ErrProviderUnreachable) {
		t.Fatalf("5xx = %v", err)
	}
	s2, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelSecond)
	m2, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if s2.LastErrorCode != "provider_unreachable" || m2.LastErrorCode != "" {
		t.Errorf("error codes: second %q main %q", s2.LastErrorCode, m2.LastErrorCode)
	}

	// invalid_grant: Reconnect, one integration.refresh row, one call, no loop.
	env.idp.tokenStatus, env.idp.tokenErr = 400, "invalid_grant"
	env.idp.mu.Lock()
	env.idp.refreshOf = map[string]string{}
	env.idp.mu.Unlock()
	env.now = env.now.Add(2 * time.Hour) // the cached access credential has expired
	calls = env.idp.tokenCalls
	for i := 0; i < 3; i++ {
		if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef); !errors.Is(err, ErrConnectAgain) {
			t.Fatalf("invalid_grant call %d = %v", i, err)
		}
	}
	if env.idp.tokenCalls != calls+1 {
		t.Errorf("%d token calls for 3 requests", env.idp.tokenCalls-calls)
	}
	if n := env.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'integration.refresh' AND detail = 'reconnect account=main'`); n != 1 {
		t.Errorf("%d integration.refresh rows", n)
	}
	if st := env.oc.AccountStates(ctx, IntegrationGoogleMail); st[0].State != "reconnect" {
		t.Errorf("states = %+v", st)
	}
	// Connecting again clears it.
	env.idp.tokenStatus = 0
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	if st := env.oc.AccountStates(ctx, IntegrationGoogleMail); st[0].State != "connected" {
		t.Errorf("states after reconnect = %+v", st)
	}
}

// Nothing a provider echoes reaches a log line or a returned error: only the
// RetrieveError's code, and only from a fixed list.
func TestTokenCallErrorsNeverLogOrReturnTheProvidersText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newOAuthEnv(t)
	if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	m, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	env.idp.echo = planted()
	for _, code := range []string{"invalid_grant", planted(), "weird code " + planted()} {
		env.idp.tokenStatus, env.idp.tokenErr = 400, code
		env.now = env.now.Add(2 * time.Hour)
		if _, err := env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef); err == nil || strings.Contains(err.Error(), planted()) {
			t.Fatalf("refresh error %v", err)
		}
		// Unlock it again for the next code: a reconnect clears the status.
		env.idp.tokenStatus = 0
		if err := env.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); err != nil {
			t.Fatal(err)
		}
	}
	state, p := env.start(t, IntegrationGoogleMail, LabelMain)
	env.idp.codes["c-x"] = addrA
	env.idp.tokenStatus, env.idp.tokenErr = 400, planted()
	_, err := env.oc.Callback(ctx, env.callbackIn(p, state, "c-x"))
	if err == nil || strings.Contains(err.Error(), planted()) || strings.Contains(err.Error(), "http") {
		t.Fatalf("exchange error %v", err)
	}
	logs := env.logs.String()
	if strings.Contains(logs, planted()) || strings.Contains(logs, "leakscan") || strings.Contains(logs, "weird code") {
		t.Errorf("a token error reached the log: %s", logs)
	}
	if !strings.Contains(logs, "code=invalid_grant") || !strings.Contains(logs, "code=token_error") {
		t.Errorf("the log lacks the fixed codes: %s", logs)
	}
	if got := tokenErrorCodeFor(t, env, "invalid_grant"); got != "invalid_grant" {
		t.Errorf("code = %q", got)
	}
}

func tokenErrorCodeFor(t *testing.T, env *oauthEnv, code string) string {
	t.Helper()
	env.idp.tokenStatus, env.idp.tokenErr = 400, code
	defer func() { env.idp.tokenStatus = 0 }()
	p := env.oc.Providers[IntegrationGoogleMail]
	_, err := env.oc.exchange(context.Background(), p, testClient, mustSecret(t, env), "x", OAuthStateRecord{RedirectURI: testBase})
	c, _ := tokenErrorCode(err)
	return c
}

// Rule (d): the planted address goes through every path and reaches no sink.
func TestPlantedAddressReachesNoSink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newOAuthEnv(t)
	env.idp.echo = planted()
	var texts []string
	note := func(err error) {
		if err != nil {
			texts = append(texts, err.Error())
		}
	}
	note(env.connectAs(t, IntegrationGoogleMail, LabelMain, planted()))   // connect
	note(env.connectAs(t, IntegrationGoogleMail, LabelSecond, planted())) // duplicate refusal
	note(env.connectAs(t, IntegrationGoogleMail, LabelMain, planted()))   // reconnect
	m, _ := env.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if _, err := env.oc.TestAccount(ctx, IntegrationGoogleMail, LabelMain, actorFor()); err != nil { // test
		note(err)
	}
	env.now = env.now.Add(2 * time.Hour)
	env.idp.rotate = true
	_, err := env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef) // refresh
	note(err)
	env.idp.tokenStatus, env.idp.tokenErr = 400, "invalid_grant"
	env.now = env.now.Add(2 * time.Hour)
	_, err = env.oc.accessFor(ctx, IntegrationGoogleMail, m.AccountRef) // a failing refresh
	note(err)
	env.idp.tokenStatus = 0
	env.idp.probeStatus = 500
	note(env.connectAs(t, IntegrationGoogleMail, LabelSecond, planted())) // a failing probe
	env.idp.probeStatus = 0
	note(env.oc.Disconnect(ctx, IntegrationGoogleMail, LabelMain, actorFor())) // disconnect
	note(env.connectAs(t, IntegrationGoogleMail, LabelMain, planted()))
	if _, err := env.gate.RevokeAs(ctx, IntegrationGoogleMail, env.gate.Actor); err != nil { // grant off
		t.Fatal(err)
	}
	// The zoho path (an account id stands for the identity) and the calendar.
	note(env.connectAs(t, IntegrationGoogleCalendar, LabelMain, planted()))
	note(env.connectAs(t, IntegrationZohoMail, LabelCompany, planted()))

	scan := leakscan.New(leakscan.Planted()[11:12])
	check := func(sink string, data []byte) {
		for _, f := range scan.Scan(sink, data) {
			t.Errorf("%s", f)
		}
	}
	// Errors: every returned text, and no URL in any of them.
	for _, tx := range texts {
		check("error text", []byte(tx))
		if strings.Contains(tx, "http") || strings.Contains(tx, "://") {
			t.Errorf("an error holds a URL: %q", tx)
		}
	}
	check("log", env.logs.Bytes())
	// The HMAC values must not be in logs or audit either.
	var refs []string
	rows, _ := env.db.Query(`SELECT external_ref FROM integration_connections WHERE external_ref IS NOT NULL`)
	for rows.Next() {
		var r string
		rows.Scan(&r)
		refs = append(refs, r)
	}
	rows.Close()
	// Audit rows: every column.
	arows, err := env.db.Query(`SELECT COALESCE(actor_ref,''), action, COALESCE(target_ref,''), outcome, COALESCE(detail,'') FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	var audit strings.Builder
	for arows.Next() {
		var a, b, c, d, e string
		arows.Scan(&a, &b, &c, &d, &e)
		audit.WriteString(a + "|" + b + "|" + c + "|" + d + "|" + e + "\n")
	}
	arows.Close()
	check("audit", []byte(audit.String()))
	for _, r := range refs {
		hexPart := strings.TrimPrefix(r, "h1:")
		if strings.Contains(audit.String(), hexPart) || strings.Contains(env.logs.String(), hexPart) {
			t.Error("an external_ref value reached the audit rows or the log")
		}
	}
	// Every table of the database and the database file itself.
	env.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	check("database dump", dumpAll(t, env))
	if raw, err := os.ReadFile(env.dbDir + "/c.db"); err == nil {
		check("database file", raw)
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_connections WHERE display_label IS NOT NULL`) != 0 {
		t.Error("display_label is not NULL on every account row")
	}
	for _, r := range refs {
		if !refPattern.MatchString(r) {
			t.Errorf("external_ref %q has the wrong shape", r)
		}
	}
	// The audit rows are fixed words and the label.
	orows, _ := env.db.Query(`SELECT detail FROM audit_events WHERE action = 'integration.connect'`)
	for orows.Next() {
		var d string
		orows.Scan(&d)
		if !connectDetail.MatchString(d) {
			t.Errorf("integration.connect detail %q", d)
		}
	}
	orows.Close()
	_ = repository.ConnectionAccount{}
}

// GYST-291: Zoho's token answer may leave the scope field out. It is accepted
// only when every condition holds; the page says so in fixed words.
func TestZohoMissingScopeFieldConnectsAndIsAuditedAsUnreported(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	env.idp.omitScope = true
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, addrA); err != nil {
		t.Fatalf("complete zoho answer without the field: %v", err)
	}
	var d string
	if err := env.db.QueryRow(`SELECT detail FROM audit_events WHERE action = 'integration.connect'`).Scan(&d); err != nil || d != "ok scope_unreported account=company" {
		t.Errorf("audit detail %q (%v)", d, err)
	}
	st := env.oc.AccountStates(context.Background(), IntegrationZohoMail)
	if len(st) != 1 || st[0].State != "connected" || !st[0].ScopeUnreported {
		t.Errorf("states %+v", st)
	}
	if env.count(t, `SELECT COUNT(*) FROM integration_credentials WHERE kind = 'oauth_refresh' AND state = 'active'`) != 1 {
		t.Error("no credential stored")
	}
	if env.idp.probeCalls != 1 {
		t.Errorf("%d probe calls: no extra probe at connect time", env.idp.probeCalls)
	}
	// A complete answer with the field leaves no note.
	env2 := newOAuthEnv(t)
	if err := env2.connectAs(t, IntegrationZohoMail, LabelCompany, addrA); err != nil {
		t.Fatal(err)
	}
	if st := env2.oc.AccountStates(context.Background(), IntegrationZohoMail); len(st) != 1 || st[0].ScopeUnreported {
		t.Errorf("states %+v", st)
	}
}

// A base URL that still ends in "/" gives one slash in the callback address.
func TestRedirectURIHasOneSlashWhateverTheBaseEndsWith(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	for _, base := range []string{env.oc.BaseURL, env.oc.BaseURL + "/"} {
		env.oc.BaseURL = base
		for _, p := range env.oc.Providers {
			got := env.oc.RedirectURI(p)
			if strings.Contains(strings.TrimPrefix(got, "https://"), "//") || !strings.HasSuffix(got, p.CallbackPath) {
				t.Errorf("%q gives %q", base, got)
			}
		}
	}
}

// A JSON "scope": null is read as absent (oauth2's Extra cannot tell the two
// apart), so Zoho with every other condition connects with the note and Google
// is refused. Pinned so a library change shows up here.
func TestNullScopeCountsAsAbsent(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	env.idp.nullScope = true
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, addrA); err != nil {
		t.Fatalf("zoho null scope: %v", err)
	}
	if st := env.oc.AccountStates(context.Background(), IntegrationZohoMail); len(st) != 1 || !st[0].ScopeUnreported {
		t.Errorf("states %+v", st)
	}
	env2 := newOAuthEnv(t)
	env2.idp.nullScope = true
	if err := env2.connectAs(t, IntegrationGoogleMail, LabelMain, addrA); codeOf(err) != CodeScopeUnreported {
		t.Errorf("google null scope: %v", err)
	}
}

// A passing connection test keeps the unreported-scope note: one working read
// says nothing about the permissions Zoho did not list. A failing test replaces
// it, and a new connect whose answer lists the scope clears it.
func TestUnreportedNoteSurvivesAPassingTestAndYieldsToAFailure(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	env.idp.omitScope = true
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, addrA); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	noted := func() bool {
		st := env.oc.AccountStates(ctx, IntegrationZohoMail)
		return len(st) == 1 && st[0].ScopeUnreported
	}
	env.oc.lastTest = map[string]time.Time{}
	if out, err := env.oc.TestAccount(ctx, IntegrationZohoMail, LabelCompany, actorFor()); err != nil || out != "ok" {
		t.Fatalf("test: %q %v", out, err)
	}
	if !noted() {
		t.Error("the note went after a passing test")
	}
	env.oc.lastTest = map[string]time.Time{}
	env.idp.probeStatus = 401
	if out, _ := env.oc.TestAccount(ctx, IntegrationZohoMail, LabelCompany, actorFor()); out != "reconnect" {
		t.Fatalf("failing test: %q", out)
	}
	if noted() {
		t.Error("the note stayed after a failed test")
	}
	env.idp.probeStatus, env.idp.omitScope = 0, false
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, addrA); err != nil {
		t.Fatal(err)
	}
	if noted() {
		t.Error("a connect that lists the scope kept the note")
	}
}

// Every word the connect flow audits gets its outcome: ok and "ok
// scope_unreported" succeed, denied is denied, all the rest failed. (On 49642a5
// the Zoho exception was audited as failed.)
func TestEveryConnectAuditWordHasItsOutcome(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		CodeOK: AuditOutcomeSuccess, CodeOK + " scope_unreported": AuditOutcomeSuccess,
		CodeDenied:       AuditOutcomeDenied,
		CodeStateInvalid: AuditOutcomeFailed, CodeScopeMismatch: AuditOutcomeFailed, CodeScopeUnreported: AuditOutcomeFailed,
		"incomplete_answer": AuditOutcomeFailed, CodeDuplicate: AuditOutcomeFailed, CodeMatchUnavailable: AuditOutcomeFailed,
		CodeExchangeFailed: AuditOutcomeFailed, CodeProbeFailed: AuditOutcomeFailed, CodeStoreFailed: AuditOutcomeFailed,
		CodeGateOff: AuditOutcomeFailed, CodeNotConfigured: AuditOutcomeFailed,
	}
	env := newOAuthEnv(t)
	for word, outcome := range want {
		env.db.Exec(`DELETE FROM audit_events`)
		env.oc.audit(context.Background(), actorFor(), AuditActionIntegrationConnect, IntegrationZohoMail, word, LabelCompany)
		var got, detail string
		if err := env.db.QueryRow(`SELECT outcome, detail FROM audit_events`).Scan(&got, &detail); err != nil {
			t.Fatalf("%q: %v", word, err)
		}
		if got != outcome || detail != word+" account=company" {
			t.Errorf("%q: outcome %q detail %q, want %q", word, got, detail, outcome)
		}
	}
	// The real flow: the Zoho exception is a success row.
	env.db.Exec(`DELETE FROM audit_events`)
	env.idp.omitScope = true
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, addrA); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := env.db.QueryRow(`SELECT outcome FROM audit_events WHERE action = 'integration.connect'`).Scan(&got); err != nil || got != AuditOutcomeSuccess {
		t.Errorf("zoho exception audited as %q (%v)", got, err)
	}
}

// A backup of a database that holds connected accounts has no refresh or
// access credential, no client secret, no key bytes and no account address.
func TestBackupOfAConnectedDatabaseHoldsNoSecretOrAddress(t *testing.T) {
	t.Parallel()
	env := newOAuthEnv(t)
	for _, c := range []struct{ grant, label string }{{IntegrationGoogleMail, LabelMain}, {IntegrationZohoMail, LabelCompany}} {
		if err := env.connectAs(t, c.grant, c.label, planted()); err != nil {
			t.Fatal(err)
		}
	}
	env.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	dest := filepath.Join(t.TempDir(), "backup.db")
	if _, err := db.Backup(filepath.Join(env.dbDir, "c.db"), dest); err != nil {
		t.Fatalf("backup: %v", err)
	}
	raw, err := os.ReadFile(dest)
	if err != nil || len(raw) == 0 {
		t.Fatalf("backup unreadable: %v", err)
	}
	// The backup is scanned for: the planted refresh credential, the planted
	// account address, the planted client secret (saved by newOAuthEnv for both
	// grants), and the bytes of EVERY key file in the credentials folder. The
	// access credential ("acc-code...") is too short for a scan class, so it is
	// a plain substring check below.
	classes := []leakscan.Class{leakscan.Planted()[1], leakscan.Planted()[10], leakscan.Planted()[11]}
	keyFiles := 0
	for _, n := range keyNames(t, env.dir) {
		if filepath.Ext(n) != ".key" {
			continue
		}
		kb, err := os.ReadFile(filepath.Join(env.dir, n))
		if err != nil || len(kb) == 0 {
			t.Fatalf("key file %s unreadable: %v", n, err)
		}
		keyFiles++
		classes = append(classes, leakscan.Class{Name: "key_file_bytes:" + n, Value: string(kb), Binary: true})
	}
	if keyFiles == 0 {
		t.Fatal("no key file: the scan would prove nothing")
	}
	for _, f := range leakscan.New(classes).Scan("backup", raw) {
		t.Errorf("%s", f.String())
	}
	if strings.Contains(string(raw), "acc-code") {
		t.Error("an access credential is in the backup")
	}
	// Only the table's presence is checked here (not its row count): the backup
	// is a real copy of a database with the connections table, not an empty file.
	if !strings.Contains(string(raw), "integration_connections") {
		t.Error("backup holds no connections table")
	}
}
