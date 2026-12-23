package handlers

import (
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
)

// GYST-325: the company mailbox's "Ask every time" control on the Settings card.
// Fictional values only.

func writeFixture(t *testing.T) (*secFixture, string) {
	t.Helper()
	f := connectFixture(t)
	acct, err := services.NewAccountRef()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Svc.Gate.Store.Store(t.Context(), services.StoreInput{Integration: "zoho_mail", Kind: services.CredentialKindOAuthRefresh,
		Account: acct, ScopeProfile: "zoho_mail.v1", Secret: sealbox.NewSecret([]byte(leakscan.Planted()[1].Value))}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.DB.Exec(`INSERT INTO integration_connections(integration, account_ref, account_label, external_ref, last_test_outcome, updated_at)
		VALUES ('zoho_mail', ?, 'company', 'h1:0000000000000000000000000000000000000000000000000000000000000001', 'ok', '2026-12-01T00:00:00.000000000Z')`, acct); err != nil {
		t.Fatal(err)
	}
	return f, acct
}

func writeForm(mode string) url.Values {
	return url.Values{"integration": {"zoho_mail"}, "label": {"company"}, "mode": {mode}, "password": {testPassword}}
}

func (f *secFixture) sendMode() string {
	f.t.Helper()
	var m string
	if err := f.env.DB.QueryRow(`SELECT write_mode FROM integration_connections WHERE integration = 'zoho_mail' AND account_label = 'company'`).Scan(&m); err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *secFixture) settingsBody() string {
	return html.UnescapeString(f.do(http.MethodGet, "/settings", nil).Body.String())
}

func TestSendControlShowsOnlyForAConnectedCompanyAccountAndDefaultsToOff(t *testing.T) {
	f := connectFixture(t)
	if strings.Contains(f.settingsBody(), "Sending from the company mailbox") {
		t.Fatal("the control shows with no company account")
	}
	f, _ = writeFixture(t)
	b := f.settingsBody()
	for _, want := range []string{"Sending from the company mailbox", `data-send-mode="off"`, "Ask every time", `action="/settings/integrations/write"`} {
		if !strings.Contains(b, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if f.sendMode() != "off" {
		t.Fatal("not off by default")
	}
}

func TestSendControlGuardsChangeNothing(t *testing.T) {
	f, _ := writeFixture(t)
	post := func(name string, form url.Values, host string, want int) {
		t.Helper()
		f.freshLimiter()
		if rec := f.integPost("/settings/integrations/write", form, host); rec.Code != want {
			t.Errorf("%s = %d, want %d", name, rec.Code, want)
		}
		if f.sendMode() != "off" {
			t.Fatalf("%s changed the mode", name)
		}
		if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'integration.permission.set'`); n != 0 {
			t.Fatalf("%s wrote %d permission rows", name, n)
		}
	}
	wrong := writeForm("ask")
	wrong.Set("password", "nope")
	post("wrong password", wrong, oauthPrivateHost, http.StatusUnauthorized)
	if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'reauth.failed'`); n != 1 {
		t.Fatalf("%d reauth.failed rows", n)
	}
	empty := writeForm("ask")
	empty.Set("password", "")
	post("empty password", empty, oauthPrivateHost, http.StatusUnauthorized)
	post("public address", writeForm("ask"), oauthPublicHost, http.StatusForbidden)
	for name, mutate := range map[string]func(url.Values){
		"other integration": func(v url.Values) { v.Set("integration", "google_mail") },
		"other label":       func(v url.Values) { v.Set("label", "main") },
		"bad mode":          func(v url.Values) { v.Set("mode", "on") },
		"no mode":           func(v url.Values) { v.Del("mode") },
	} {
		form := writeForm("ask")
		mutate(form)
		post(name, form, oauthPrivateHost, http.StatusBadRequest)
	}
	f.freshLimiter()
	rec := f.do(http.MethodPost, "/settings/integrations/write", writeForm("ask"), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	if rec.Code != http.StatusForbidden || f.sendMode() != "off" {
		t.Fatalf("cross-site = %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/settings/integrations/write", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
}

func TestSendControlSetsAskThenOffWithOneAuditRowEach(t *testing.T) {
	f, _ := writeFixture(t)
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/write", writeForm("ask"), oauthPrivateHost); rec.Code != http.StatusSeeOther {
		t.Fatalf("ask = %d: %s", rec.Code, rec.Body.String())
	}
	if f.sendMode() != "ask" {
		t.Fatal("not ask")
	}
	var detail string
	if err := f.env.DB.QueryRow(`SELECT detail FROM audit_events WHERE action = 'integration.permission.set'`).Scan(&detail); err != nil || detail != "send_ask account=company" {
		t.Fatalf("audit detail %q %v", detail, err)
	}
	if !strings.Contains(f.settingsBody(), `data-send-mode="ask"`) {
		t.Error("the card does not show ask")
	}
	// The grant row never takes a mode.
	if n := f.count(`SELECT COUNT(*) FROM integration_connections WHERE integration = 'zoho_mail' AND account_ref = '' AND write_mode <> 'off'`); n != 0 {
		t.Fatal("grant row changed")
	}
	// Off works on the public address too.
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/write", writeForm("off"), oauthPublicHost); rec.Code != http.StatusSeeOther {
		t.Fatalf("off on the public address = %d", rec.Code)
	}
	if f.sendMode() != "off" || f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'integration.permission.set'`) != 2 {
		t.Fatal("off not recorded")
	}
	for _, bad := range []string{"@", leakscan.Planted()[1].Value} {
		if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = 'integration.permission.set' AND detail LIKE ?`, "%"+bad+"%"); n != 0 {
			t.Fatalf("audit holds %q", bad)
		}
	}
}

func TestSendControlRefusedWithNoCompanyAccount(t *testing.T) {
	f := connectFixture(t)
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/write", writeForm("ask"), oauthPrivateHost); rec.Code != http.StatusConflict {
		t.Fatalf("no account = %d", rec.Code)
	}
	// A company row that must reconnect cannot be set to ask either.
	f, _ = writeFixture(t)
	if _, err := f.env.DB.Exec(`UPDATE integration_connections SET last_test_outcome = 'reconnect' WHERE account_label = 'company'`); err != nil {
		t.Fatal(err)
	}
	f.freshLimiter()
	if rec := f.integPost("/settings/integrations/write", writeForm("ask"), oauthPrivateHost); rec.Code != http.StatusConflict || f.sendMode() != "off" {
		t.Fatalf("reconnect state = %d", rec.Code)
	}
}
