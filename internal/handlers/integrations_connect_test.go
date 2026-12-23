package handlers

import (
	"bytes"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
)

// GYST-291 C1a: Connect, the provider's return and the connection test, through
// the handlers. Fictional ids only; the provider is a fake behind the connector.

const connectBase = "https://box.tail1234.ts.net:3443"

type handlerIdP struct{ identity string }

func (p *handlerIdP) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
	}
	switch {
	case req.Method == http.MethodPost && req.URL.Host == "oauth2.googleapis.com":
		return reply(fmt.Sprintf(`{"access_token":"acc-1","refresh_token":%q,"expires_in":3600,"scope":%q}`,
			leakscan.Planted()[1].Value+"-h", "https://www.googleapis.com/auth/gmail.readonly"))
	case req.Host == "gmail.googleapis.com" || req.URL.Host == "gmail.googleapis.com":
		return reply(fmt.Sprintf(`{"emailAddress":%q}`, p.identity))
	}
	return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

func connectFixture(t *testing.T) *secFixture {
	t.Helper()
	f := integFixture(t)
	oc, err := services.NewOAuthConnector(f.env.Svc, connectBase, "ca")
	if err != nil {
		t.Fatal(err)
	}
	oc.Next = &handlerIdP{identity: leakscan.Planted()[11].Value}
	oc.Logger = f.h.Logger
	f.h.OAuth = oc
	return f
}

func (f *secFixture) saveClient(grant string) {
	f.freshLimiter()
	form := clientForm(leakscan.Planted()[10].Value)
	form.Set("integration", grant)
	if rec := f.integPost("/settings/integrations/client", form, oauthPrivateHost); rec.Code != http.StatusSeeOther {
		f.t.Fatalf("save client = %d", rec.Code)
	}
}

func connectForm(grant, label string) url.Values {
	return url.Values{"integration": {grant}, "label": {label}, "password": {testPassword}}
}

func (f *secFixture) accountRows() int {
	return f.count(`SELECT COUNT(*) FROM integration_connections WHERE account_ref <> ''`)
}

func TestConnectGuardsStoreNothingAndMakeNoState(t *testing.T) {
	f := connectFixture(t)
	f.saveClient("google_mail")
	post := func(name string, form url.Values, host string, want int, mutate ...func(*http.Request)) {
		t.Helper()
		f.freshLimiter()
		var rec *httptest.ResponseRecorder
		if len(mutate) > 0 {
			rec = f.do(http.MethodPost, "/settings/integrations/connect", form, mutate...)
		} else {
			rec = f.integPost("/settings/integrations/connect", form, host)
		}
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", name, rec.Code, want)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("%s redirected to %q", name, loc)
		}
		if f.accountRows() != 0 {
			t.Fatalf("%s stored an account", name)
		}
	}
	wrong := connectForm("google_mail", "main")
	wrong.Set("password", "nope")
	post("wrong password", wrong, oauthPrivateHost, http.StatusUnauthorized)
	if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'reauth.failed'`); n != 1 {
		t.Errorf("%d reauth.failed rows", n)
	}
	post("public ingress", connectForm("google_mail", "main"), oauthPublicHost, http.StatusForbidden)
	post("unknown integration", connectForm("github", "main"), oauthPrivateHost, http.StatusBadRequest)
	post("a client gate name", connectForm("google_mail_client", "main"), oauthPrivateHost, http.StatusBadRequest)
	post("label not accepted", connectForm("google_mail", "company"), oauthPrivateHost, http.StatusBadRequest)
	post("another label", connectForm("google_mail", "third"), oauthPrivateHost, http.StatusBadRequest)
	post("no client saved", connectForm("google_calendar", "main"), oauthPrivateHost, http.StatusConflict)
	post("cross-site", connectForm("google_mail", "main"), "", http.StatusForbidden, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	f.freshLimiter()
	if rec := f.do(http.MethodGet, "/settings/integrations/connect", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", rec.Code)
	}
	f.h.AuthDisabled = true
	post("sign-in disabled", connectForm("google_mail", "main"), oauthPrivateHost, http.StatusForbidden)
	f.h.AuthDisabled = false
	if _, err := f.env.Svc.Gate.RevokeAs(t.Context(), "google_mail", f.env.Svc.Gate.Actor); err != nil {
		t.Fatal(err)
	}
	post("grant switched off", connectForm("google_mail", "main"), oauthPrivateHost, http.StatusConflict)
	f.h.OAuth.BaseURL = ""
	post("no base URL", connectForm("google_mail", "main"), oauthPrivateHost, http.StatusConflict)
}

// The whole flow through the handlers: start, the provider's return, the card.
func TestConnectFlowCallbackGuardsAndTheCardShowsOnlyLabels(t *testing.T) {
	f := connectFixture(t)
	f.saveClient("google_mail")
	address := leakscan.Planted()[11].Value
	f.freshLimiter()
	rec := f.integPost("/settings/integrations/connect", connectForm("google_mail", "main"), oauthPrivateHost)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("connect = %d", rec.Code)
	}
	to, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || to.Host != "accounts.google.com" || to.Query().Get("redirect_uri") != connectBase+"/integrations/google/callback" {
		t.Fatalf("consent URL %v %v", to, err)
	}
	state := to.Query().Get("state")
	back := "/integrations/google/callback?state=" + url.QueryEscape(state) + "&code=authcode-123"

	// The callback is tailnet only, and needs the session: a forged Host or
	// forwarded header is not the tailnet.
	if r := f.do(http.MethodGet, back, nil, func(r *http.Request) { r.Host = oauthPublicHost }); r.Code != http.StatusNotFound {
		t.Errorf("public host callback = %d", r.Code)
	}
	if r := f.do(http.MethodGet, back, nil, func(r *http.Request) { r.Host = oauthPublicHost; r.Header.Set("X-Forwarded-Host", oauthPrivateHost) }); r.Code != http.StatusNotFound {
		t.Errorf("forwarded host callback = %d", r.Code)
	}
	anon := httptest.NewRequest(http.MethodGet, back, nil)
	anon.Host = oauthPrivateHost
	arec := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(arec, anon)
	if arec.Code != http.StatusSeeOther || !strings.HasPrefix(arec.Header().Get("Location"), "/login") || f.accountRows() != 0 {
		t.Errorf("no session: %d to %q, %d rows", arec.Code, arec.Header().Get("Location"), f.accountRows())
	}
	if r := f.do(http.MethodPost, back, url.Values{}, func(r *http.Request) { r.Host = oauthPrivateHost }); r.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST callback = %d", r.Code)
	}
	if r := f.do(http.MethodGet, "/integrations/other/callback", nil, func(r *http.Request) { r.Host = oauthPrivateHost }); r.Code != http.StatusNotFound {
		t.Errorf("unknown provider path = %d", r.Code)
	}

	// The real return, through the request log.
	var reqLog bytes.Buffer
	logged := RequestLog(slog.New(slog.NewTextHandler(&reqLog, &slog.HandlerOptions{Level: slog.LevelDebug})), f.h.Authenticated())
	req := httptest.NewRequest(http.MethodGet, back, nil)
	req.Host = oauthPrivateHost
	req.AddCookie(f.cookie)
	lrec := httptest.NewRecorder()
	logged.ServeHTTP(lrec, req)
	if lrec.Code != http.StatusSeeOther || lrec.Header().Get("Location") != "/settings?integrations=connected#integrations" {
		t.Fatalf("callback = %d to %q", lrec.Code, lrec.Header().Get("Location"))
	}
	for _, secret := range []string{state, "authcode-123", address} {
		if strings.Contains(reqLog.String(), secret) || strings.Contains(f.logs.String(), secret) {
			t.Errorf("a log line holds %q", secret[:6])
		}
	}
	// The same return again: the state was used.
	again := httptest.NewRequest(http.MethodGet, back, nil)
	again.Host = oauthPrivateHost
	again.AddCookie(f.cookie)
	r2 := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(r2, again)
	if r2.Header().Get("Location") != "/settings?integrations=connect_state_invalid#integrations" {
		t.Errorf("reused state = %q", r2.Header().Get("Location"))
	}
	if strings.Contains(r2.Header().Get("Location"), "authcode") || strings.Contains(r2.Header().Get("Location"), state) {
		t.Error("a redirect carries the code or the state")
	}

	// The card shows the label and a fixed status, nothing of the account.
	page := f.do(http.MethodGet, "/settings?integrations=connected", nil)
	body := html.UnescapeString(page.Body.String())
	i := strings.Index(body, `id="integrations"`)
	card := body[i : i+strings.Index(body[i:], "</section>")]
	for _, want := range []string{`data-account="main"`, "Connected", "Connect main again", "Test main"} {
		if !strings.Contains(card, want) {
			t.Errorf("card lacks %q", want)
		}
	}
	for _, fd := range leakscan.New(leakscan.Planted()).Scan("page", []byte(body)) {
		t.Errorf("%s", fd)
	}
	if f.count(`SELECT COUNT(*) FROM integration_connections WHERE display_label IS NOT NULL`) != 0 {
		t.Error("display_label is not NULL")
	}
	// A second connect of the same identity on another label is the duplicate
	// refusal, with a fixed code in the redirect. The live registry has only
	// "main" in C1a, so this part runs on a registry that also lists "second".
	p := f.h.OAuth.Providers["google_mail"]
	p.Labels = []string{"main", "second"}
	f.h.OAuth.Providers["google_mail"] = p
	f.freshLimiter()
	rec = f.integPost("/settings/integrations/connect", connectForm("google_mail", "second"), oauthPrivateHost)
	to2, _ := url.Parse(rec.Header().Get("Location"))
	dup := httptest.NewRequest(http.MethodGet, "/integrations/google/callback?state="+url.QueryEscape(to2.Query().Get("state"))+"&code=authcode-456", nil)
	dup.Host = oauthPrivateHost
	dup.AddCookie(f.cookie)
	drec := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(drec, dup)
	if drec.Header().Get("Location") != "/settings?integrations=connect_duplicate_account#integrations" {
		t.Errorf("duplicate = %q", drec.Header().Get("Location"))
	}
	if f.accountRows() != 1 {
		t.Errorf("%d account rows", f.accountRows())
	}
	// The notice for that code is fixed text.
	n := html.UnescapeString(f.do(http.MethodGet, strings.Split(drec.Header().Get("Location"), "#")[0], nil).Body.String())
	if !strings.Contains(n, "already connected") {
		t.Error("the duplicate notice is missing")
	}
	// Audit: only fixed words and the label.
	rows, _ := f.env.DB.Query(`SELECT detail FROM audit_events WHERE action = 'integration.connect'`)
	var details []string
	for rows.Next() {
		var d string
		rows.Scan(&d)
		details = append(details, d)
	}
	rows.Close()
	if strings.Join(details, ";") != "ok account=main;state_invalid;duplicate_account account=second" {
		t.Errorf("connect audit details = %v", details)
	}
}

func TestConnectionTestIsOnePerGrantPer10SecondsAndPrivateOnly(t *testing.T) {
	f := connectFixture(t)
	f.saveClient("google_mail")
	f.freshLimiter()
	rec := f.integPost("/settings/integrations/connect", connectForm("google_mail", "main"), oauthPrivateHost)
	to, _ := url.Parse(rec.Header().Get("Location"))
	cb := httptest.NewRequest(http.MethodGet, "/integrations/google/callback?state="+url.QueryEscape(to.Query().Get("state"))+"&code=c", nil)
	cb.Host = oauthPrivateHost
	cb.AddCookie(f.cookie)
	f.h.Authenticated().ServeHTTP(httptest.NewRecorder(), cb)
	if f.accountRows() != 1 {
		t.Fatal("not connected")
	}
	form := url.Values{"integration": {"google_mail"}, "label": {"main"}}
	if r := f.integPost("/settings/integrations/test", form, oauthPublicHost); r.Code != http.StatusForbidden {
		t.Errorf("public test = %d", r.Code)
	}
	r := f.integPost("/settings/integrations/test", form, oauthPrivateHost)
	if r.Code != http.StatusSeeOther || !strings.HasPrefix(r.Header().Get("Location"), "/settings?integrations=test_") {
		t.Fatalf("test = %d to %q", r.Code, r.Header().Get("Location"))
	}
	if r := f.integPost("/settings/integrations/test", form, oauthPrivateHost); r.Code != http.StatusTooManyRequests {
		t.Errorf("second test within 10 s = %d", r.Code)
	}
	if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'integration.test'`); n != 1 {
		t.Errorf("%d integration.test rows", n)
	}
	if r := f.integPost("/settings/integrations/test", url.Values{"integration": {"google_mail"}, "label": {"third"}}, oauthPrivateHost); r.Code != http.StatusBadRequest && r.Code != http.StatusTooManyRequests {
		t.Errorf("unknown label test = %d", r.Code)
	}
}

// C1a's live registry lists only "main" for the Google grants and "company" for
// Zoho. Nothing in the route special-cases "second": Start refuses it before any
// state record, and nothing is written.
func TestConnectRefusesTheLabelSecondWithTheLiveRegistry(t *testing.T) {
	f := connectFixture(t)
	f.saveClient("google_mail")
	snap := func() string {
		var b strings.Builder
		for _, q := range []string{
			`SELECT integration||account_ref||COALESCE(account_label,'') FROM integration_connections ORDER BY 1`,
			`SELECT uid||integration||account_ref||generation||key_id||state FROM integration_credentials ORDER BY 1`,
			`SELECT uid||state FROM integration_client_secrets ORDER BY 1`,
		} {
			rows, err := f.env.DB.Query(q)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var s string
				rows.Scan(&s)
				b.WriteString(s + "\n")
			}
			rows.Close()
		}
		keys, _ := f.env.Svc.Gate.Store.KeyFilesOf("google_mail")
		fmt.Fprint(&b, keys)
		return b.String()
	}
	before := snap()
	f.freshLimiter()
	rec := f.integPost("/settings/integrations/connect", connectForm("google_mail", "second"), oauthPrivateHost)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("label second = %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if snap() != before {
		t.Error("a refused label changed an account row, a credential row or a credential file")
	}
	_, err := f.h.OAuth.Start(t.Context(), services.StartInput{Grant: "google_mail", Label: "second", SessionHash: "s"})
	var oe *services.OAuthError
	if !errors.As(err, &oe) || oe.Code != services.CodeBadAccount {
		t.Errorf("Start = %v, want unknown_account", err)
	}
	if oe.Code != "unknown_account" {
		t.Errorf("code %q", oe.Code)
	}
	if f.h.OAuth.States.Len() != 0 {
		t.Error("a refused label made a state record")
	}
}

// A callback without a session goes to plain /login: no next, none of the
// provider's query (the code and the state must not ride into a login URL).
func TestCallbackWithoutASessionRedirectsToPlainLogin(t *testing.T) {
	f := connectFixture(t)
	for _, path := range []string{"/integrations/google/callback", "/integrations/zoho/callback"} {
		req := httptest.NewRequest(http.MethodGet, path+"?state=state-xyz-123&code=code-abc-456", nil)
		req.Host = oauthPrivateHost
		rec := httptest.NewRecorder()
		f.h.Authenticated().ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Fatalf("%s = %d to %q", path, rec.Code, rec.Header().Get("Location"))
		}
		all := rec.Body.String() + fmt.Sprint(rec.Header())
		if strings.Contains(all, "state-xyz-123") || strings.Contains(all, "code-abc-456") {
			t.Errorf("%s: the code or the state is in the answer", path)
		}
	}
	// A normal page keeps its next.
	req := httptest.NewRequest(http.MethodGet, "/settings?x=1", nil)
	rec := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(rec, req)
	if rec.Header().Get("Location") != "/login?next=%2Fsettings%3Fx%3D1" {
		t.Errorf("settings = %q", rec.Header().Get("Location"))
	}
	// Only the exact callback paths: a lookalike keeps its next.
	req = httptest.NewRequest(http.MethodGet, "/integrations/google/callback/x?code=c", nil)
	rec = httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(rec, req)
	if !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Errorf("lookalike = %q", rec.Header().Get("Location"))
	}
}

// GYST-291: the two new refusal codes have their own fixed texts, and the
// unreported-scope note is fixed words.
func TestNewRefusalCodesAndTheUnreportedNoteAreFixedText(t *testing.T) {
	a := connectNotice("connect_" + services.CodeScopeUnreported)
	b := connectNotice("connect_" + services.CodeTokenIncomplete)
	m := connectNotice("connect_" + services.CodeScopeMismatch)
	if a == "" || b == "" || a == b || a == m || b == m || a == integMsgConnectFail || b == integMsgConnectFail {
		t.Errorf("texts are not separate: %q %q %q", a, b, m)
	}
	if got := accountText(services.AccountState{Label: "company", State: "connected", ScopeUnreported: true}); got != "Connected. Zoho did not list the permissions it gave." {
		t.Errorf("note = %q", got)
	}
	if got := accountText(services.AccountState{Label: "company", State: "connected"}); got != "Connected" {
		t.Errorf("plain = %q", got)
	}
}

// A forged forwarded header cannot turn a public request into a private one:
// the ingress is the Host the proxy served, never X-Forwarded-*.
func TestForgedForwardedHeadersDoNotOpenConnect(t *testing.T) {
	f := connectFixture(t)
	f.saveClient("google_mail")
	f.freshLimiter()
	rec := f.do(http.MethodPost, "/settings/integrations/connect", connectForm("google_mail", "main"), func(r *http.Request) {
		r.Host = oauthPublicHost
		r.Header.Set("X-Forwarded-Host", oauthPrivateHost)
		r.Header.Set("X-Forwarded-For", "100.64.0.7")
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Forwarded", "host="+oauthPrivateHost+";for=100.64.0.7")
		r.Header.Set("CF-Connecting-IP", "100.64.0.7")
	})
	if rec.Code != http.StatusForbidden || rec.Header().Get("Location") != "" {
		t.Errorf("forged headers = %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if f.accountRows() != 0 || f.h.OAuth.States.Len() != 0 {
		t.Error("a refused connect left state")
	}
}

// GYST-306: the callback address is the configured base, never a host the
// request names. A connect from the private host that carries forwarded
// headers naming a foreign host still gets the real consent URL, with no trace
// of the foreign host, and the callback with that state still connects.
func TestConnectIgnoresForwardedHostsForTheCallbackAddress(t *testing.T) {
	const foreign = "foreign-host.example.invalid"
	f := connectFixture(t)
	f.saveClient("google_mail")
	f.freshLimiter()
	rec := f.do(http.MethodPost, "/settings/integrations/connect", connectForm("google_mail", "main"), func(r *http.Request) {
		r.Host = oauthPrivateHost
		r.Header.Set("X-Forwarded-Host", foreign)
		r.Header.Set("Forwarded", "host="+foreign+";proto=https")
		r.Header.Set("X-Forwarded-Proto", "https")
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("connect = %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	to, err := url.Parse(loc)
	if err != nil || to.Host != "accounts.google.com" || to.Query().Get("redirect_uri") != connectBase+"/integrations/google/callback" {
		t.Fatalf("consent URL %q %v", loc, err)
	}
	if strings.Contains(strings.ToLower(loc), foreign) || strings.Contains(strings.ToLower(rec.Body.String()), foreign) {
		t.Errorf("the foreign host is in the answer")
	}
	back := "/integrations/google/callback?state=" + url.QueryEscape(to.Query().Get("state")) + "&code=authcode-123"
	cb := f.do(http.MethodGet, back, nil, func(r *http.Request) { r.Host = oauthPrivateHost })
	if cb.Code != http.StatusSeeOther || cb.Header().Get("Location") != "/settings?integrations=connected#integrations" {
		t.Errorf("callback = %d to %q", cb.Code, cb.Header().Get("Location"))
	}
	if f.accountRows() != 1 {
		t.Errorf("%d account rows", f.accountRows())
	}
}

// headerOf returns the status words of one integration's header line.
func headerOf(t *testing.T, body, label string) string {
	t.Helper()
	open := "<b>" + label + "</b> <span class=\"meta\">· "
	i := strings.Index(body, open)
	if i < 0 {
		t.Fatalf("no header for %q", label)
	}
	rest := body[i+len(open):]
	return rest[:strings.Index(rest, "</span>")]
}

// GYST-336: the grant's header followed only the server-set keys, so it said
// "Not set" beside a connected main account.
func TestIntegrationsHeaderSaysConnectedWhenMainAccountIs(t *testing.T) {
	f := connectFixture(t)
	ctx := t.Context()
	svc := f.env.Svc
	if got := headerOf(t, f.settingsBody(), "Google Calendar"); got != "Not set" {
		t.Fatalf("before any account the header says %q", got)
	}
	ref, _ := services.NewAccountRef()
	if err := svc.Repo.InsertAccount(ctx, services.IntegrationGoogleCalendar, ref, services.LabelMain, clock.FormatInstant(svc.Now())); err != nil {
		t.Fatal(err)
	}
	if err := svc.Gate.Store.Store(ctx, services.StoreInput{Integration: services.IntegrationGoogleCalendar, Kind: services.CredentialKindOAuthRefresh,
		Account: ref, ScopeProfile: f.h.OAuth.Providers[services.IntegrationGoogleCalendar].ScopeProfile, Secret: sealbox.NewSecret([]byte("fictional-refresh-credential-0001"))}); err != nil {
		t.Fatal(err)
	}
	body := f.settingsBody()
	if got := headerOf(t, body, "Google Calendar"); got != "Connected" {
		t.Errorf("header says %q, want Connected", got)
	}
	if !strings.Contains(body, `data-account="main" data-account-state="connected"`) {
		t.Error("the main account line is not Connected")
	}
	if got := headerOf(t, body, "Google Mail"); got != "Not set" {
		t.Errorf("Google Mail header says %q", got)
	}
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/revoke", url.Values{"integration": {services.IntegrationGoogleCalendar}, "password": {testPassword}}, ""); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke = %d", rec.Code)
	}
	if got := headerOf(t, f.settingsBody(), "Google Calendar"); got != "Switched off" {
		t.Errorf("after revoke the header says %q", got)
	}
}
