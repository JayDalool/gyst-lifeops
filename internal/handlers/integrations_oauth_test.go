package handlers

import (
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/leakscan"
)

// GYST-290: the client pair entry on the Settings card. Fictional values only.

const (
	oauthPrivateHost = "box.tail1234.ts.net"
	oauthPublicHost  = "gyst.example.test"
	// Not "fictional-...": see the note in services/oauth_clients_test.go.
	oauthClientID = "cid-0123456789.apps.example"
)

func (f *secFixture) freshLimiter() {
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
}

func clientForm(secret string) url.Values {
	return url.Values{"integration": {"google_calendar"}, "client_id": {oauthClientID}, "client_secret": {secret}, "password": {testPassword}}
}

func TestClientEntryGuardsStoreNothing(t *testing.T) {
	secret := leakscan.Planted()[10].Value
	f := integFixture(t)
	stored := func() int {
		return f.count(`SELECT (SELECT COUNT(*) FROM integration_client_secrets) + (SELECT COUNT(*) FROM integration_connections)`)
	}
	post := func(name string, form url.Values, host string, want int) {
		t.Helper()
		f.freshLimiter()
		rec := f.integPost("/settings/integrations/client", form, host)
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", name, rec.Code, want)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("%s echoed the secret", name)
		}
		if stored() != 0 {
			t.Fatalf("%s stored something", name)
		}
	}
	wrong := clientForm(secret)
	wrong.Set("password", "nope")
	post("wrong password", wrong, oauthPrivateHost, http.StatusUnauthorized)
	if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'reauth.failed'`); n != 1 {
		t.Fatalf("%d reauth.failed rows", n)
	}
	empty := clientForm(secret)
	empty.Del("password")
	post("no password", empty, oauthPrivateHost, http.StatusUnauthorized)
	post("public ingress", clientForm(secret), oauthPublicHost, http.StatusForbidden)
	unknown := clientForm(secret)
	unknown.Set("integration", "github")
	post("a gate that is not a grant", unknown, oauthPrivateHost, http.StatusBadRequest)
	clientGate := clientForm(secret)
	clientGate.Set("integration", "google_calendar_client")
	post("a client gate name", clientGate, oauthPrivateHost, http.StatusBadRequest)
	bad := clientForm(secret)
	bad.Set("client_id", "pat@example.com")
	post("malformed client id", bad, oauthPrivateHost, http.StatusBadRequest)
	noSecret := clientForm("")
	post("empty secret", noSecret, oauthPrivateHost, http.StatusBadRequest)
	big := clientForm(strings.Repeat("a", 20<<10))
	post("over the body limit", big, oauthPrivateHost, http.StatusBadRequest)

	f.freshLimiter()
	if rec := f.do(http.MethodPost, "/settings/integrations/client", clientForm(secret), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site = %d", rec.Code)
	}
	for _, p := range []string{"/settings/integrations/client", "/settings/integrations/client/remove"} {
		if rec := f.do(http.MethodGet, p, nil); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s = %d", p, rec.Code)
		}
	}
	f.h.AuthDisabled = true
	post("sign-in disabled", clientForm(secret), oauthPrivateHost, http.StatusForbidden)
	f.h.AuthDisabled = false
	if stored() != 0 {
		t.Fatal("a refused request stored something")
	}
}

func TestClientSaveReplaceRemoveAndTheCardShowsOnlyFixedWords(t *testing.T) {
	secret := leakscan.Planted()[10].Value
	f := integFixture(t)
	f.freshLimiter()
	rec := f.integPost("/settings/integrations/client", clientForm(secret), oauthPrivateHost)
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "fictional") {
		t.Fatalf("save = %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	body := html.UnescapeString(f.do(http.MethodGet, rec.Header().Get("Location"), nil).Body.String())
	for _, want := range []string{"Google Calendar client", "Saved 2", "ID ending", "Remove client"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// The ID is public but the card shows only its last 4 characters.
	for _, bad := range []string{secret, oauthClientID, oauthClientID[:len(oauthClientID)-4], "0123456789"} {
		if strings.Contains(body, bad) {
			t.Errorf("page shows %q", bad)
		}
	}
	// Replace: one active row, the old key file gone.
	f.freshLimiter()
	f2 := clientForm(secret + "-next")
	if rec := f.integPost("/settings/integrations/client", f2, oauthPrivateHost); rec.Code != http.StatusSeeOther {
		t.Fatalf("replace = %d", rec.Code)
	}
	if n := f.count(`SELECT COUNT(*) FROM integration_client_secrets WHERE state = 'active'`); n != 1 {
		t.Fatalf("%d active client rows after a replace", n)
	}
	if n := f.count(`SELECT COUNT(*) FROM integration_client_secrets`); n != 2 {
		t.Fatalf("%d client rows after a replace, want the revoked one and the new one", n)
	}
	// Remove touches only the client, not the grant's gate.
	f.freshLimiter()
	rm := url.Values{"integration": {"google_calendar"}, "password": {testPassword}}
	if rec := f.integPost("/settings/integrations/client/remove", rm, oauthPrivateHost); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove = %d", rec.Code)
	}
	if n := f.count(`SELECT COUNT(*) FROM integration_client_secrets WHERE state = 'active'`); n != 0 {
		t.Fatal("client row still active after remove")
	}
	if f.env.Svc.Gate.Allowed(t.Context(), "google_calendar") != nil {
		t.Fatal("removing the client switched the grant off")
	}
	body = html.UnescapeString(f.do(http.MethodGet, "/settings", nil).Body.String())
	if !strings.Contains(body, "Not saved") || strings.Contains(body, "Remove client") {
		t.Error("card does not show Not saved after a remove")
	}
}

// Audit rows hold ids and outcomes only: a save, a replace, a remove and a
// failed save push the secret, the client ID and an address through every sink,
// and none appears in the audit table, the log, the db file or the pages.
func TestClientEntryLeaksNothingAndAuditsFixedWords(t *testing.T) {
	secret := leakscan.Planted()[10].Value
	f := integFixture(t)
	var pages []byte
	step := func(path string, form url.Values) {
		f.freshLimiter()
		rec := f.integPost(path, form, oauthPrivateHost)
		pages = append(pages, rec.Body.Bytes()...)
		pages = append(pages, rec.Header().Get("Location")...)
	}
	step("/settings/integrations/client", clientForm(secret))
	step("/settings/integrations/client", clientForm(secret+"-next"))
	bad := clientForm(secret)
	bad.Set("client_id", "pat@example.com")
	step("/settings/integrations/client", bad)
	wrong := clientForm(secret)
	wrong.Set("password", "pat@example.com")
	step("/settings/integrations/client", wrong)
	step("/settings/integrations/client/remove", url.Values{"integration": {"google_calendar"}, "password": {testPassword}})
	pages = append(pages, f.do(http.MethodGet, "/settings", nil).Body.Bytes()...)

	rows, err := f.env.DB.Query(`SELECT action, target_ref, outcome, detail, actor_ref FROM audit_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var audits []byte
	seen := map[string]bool{}
	for rows.Next() {
		var a, tg, o, d, ar string
		rows.Scan(&a, &tg, &o, &d, &ar)
		if d == "redacted" {
			t.Errorf("a detail was redacted: %s %s", a, tg)
		}
		seen[a+" "+tg+" "+o+" "+d] = true
		audits = append(audits, a+" "+tg+" "+o+" "+d+" "+ar+"\n"...)
	}
	rows.Close()
	for _, want := range []string{
		"credential.created credential:google_calendar_client success client_saved",
		"credential.denied credential:google_calendar_client failed client_save_failed",
		"credential.revoked credential:google_calendar_client success client_removed",
	} {
		if !seen[want] {
			t.Errorf("no audit row %q (have %v)", want, seen)
		}
	}
	bak := filepath.Join(t.TempDir(), "b.db")
	if _, err := f.env.DB.Exec(`VACUUM INTO ?`, bak); err != nil {
		t.Fatal(err)
	}
	dbBytes, _ := os.ReadFile(bak)
	// The address and the client ID are short or plain: checked as substrings too.
	s := leakscan.New(leakscan.Planted())
	for name, data := range map[string][]byte{"audit": audits, "log": f.logs.Bytes(), "pages": pages, "db": dbBytes} {
		for _, fd := range s.Scan(name, data) {
			t.Errorf("%s", fd.String())
		}
		if strings.Contains(string(data), "pat@example.com") {
			t.Errorf("%s holds the address", name)
		}
		if name != "db" && strings.Contains(string(data), oauthClientID) {
			t.Errorf("%s holds the client ID", name)
		}
	}
	if len(audits) == 0 {
		t.Fatal("no audit rows: the scan proves nothing")
	}
}

// GYST-312: a failed client save answers with the error inside the Integrations
// card, and the page brings it into view and lands on #integrations.
func TestFailedClientSaveShowsItsErrorOnTheCard(t *testing.T) {
	f := integFixture(t)
	f.freshLimiter()
	wrong := clientForm(leakscan.Planted()[10].Value)
	wrong.Set("password", "not-the-sign-in-"+testPassword)
	rec := f.integPost("/settings/integrations/client", wrong, oauthPrivateHost)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong sign-in = %d", rec.Code)
	}
	body := rec.Body.String()
	i := strings.Index(body, `id="integrations"`)
	if i < 0 {
		t.Fatal("no Integrations card on the error page")
	}
	card := body[i : i+strings.Index(body[i:], "</section>")]
	if !strings.Contains(card, `role="alert" data-integrations-error>`+html.EscapeString(integMsgPassword)) {
		t.Errorf("the error is not on the card: %.300s", card)
	}
	if !strings.Contains(card, "/static/js/settings-integrations.js") {
		t.Error("the card does not load the script that brings the error into view")
	}
	if strings.Contains(body[:i], "data-integrations-error") {
		t.Error("the error also shows above the card")
	}
	js, err := os.ReadFile("../../web/static/js/settings-integrations.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"#integrations", "scrollIntoView", "replaceState"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("script lacks %q", want)
		}
	}
	ok := f.do(http.MethodGet, "/settings", nil).Body.String()
	if strings.Contains(ok, "settings-integrations.js") {
		t.Error("the script loads with no error to show")
	}
}
