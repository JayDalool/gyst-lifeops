package services

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// GYST-290: the oauth_client kind on GYST-201's store, routed to its own table.
// Every secret is made up.

const (
	clientGate = "google_calendar_client"
	// Not "fictional-...": the leak scan matches any 12-character window of a
	// planted value, and the (public) client ID is stored in plain text.
	clientTestID  = "cid-0123456789.apps.example"
	clientAccount = "" // a client secret has no account
)

func clientSecretValue() string { return leakscan.Planted()[10].Value }

func clientStoreInput(secret string) StoreInput {
	return StoreInput{Integration: clientGate, Kind: CredentialKindOAuthClient, Account: clientAccount,
		ScopeProfile: OAuthClientScope, Secret: sealbox.NewSecret([]byte(secret))}
}

func clientService(t *testing.T) (*credEnv, *Integrations, *Service) {
	t.Helper()
	e, m := newGateEnv(t, GatedIntegrations...)
	svc := &Service{Clock: clock.Clock{Now: e.store.Now, Loc: time.UTC}, Repo: e.repo, Gate: m}
	return e, m, svc
}

func tableCount(t *testing.T, e *credEnv, table string) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestClientSecretRoundTripLivesOnlyInItsOwnTable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newCredEnv(t)
	connect(t, e, fakeRefresh) // a grant credential beside it
	if err := e.store.Store(ctx, clientStoreInput(clientSecretValue())); err != nil {
		t.Fatal(err)
	}
	if tableCount(t, e, "integration_client_secrets") != 1 || tableCount(t, e, "integration_credentials") != 1 {
		t.Fatal("a client secret must be in integration_client_secrets only")
	}
	o, err := e.store.Open(ctx, clientGate, CredentialKindOAuthClient, "")
	if err != nil || string(o.Secret.Reveal()) != clientSecretValue() || o.Row.Kind != CredentialKindOAuthClient || o.Row.AccountRef != "" {
		t.Fatalf("open: %v kind=%q", err, o.Row.Kind)
	}
	if err := e.store.CommitRefresh(ctx, o, sealbox.NewSecret([]byte(clientSecretValue()+"-2"))); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if err := e.store.Rotate(ctx, clientGate, CredentialKindOAuthClient, ""); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	o, err = e.store.Open(ctx, clientGate, CredentialKindOAuthClient, "")
	if err != nil || string(o.Secret.Reveal()) != clientSecretValue()+"-2" || o.Row.Generation != 3 {
		t.Fatalf("after refresh and rotate: %v gen=%d", err, o.Row.Generation)
	}
	// uid-only calls reach the sibling table.
	row, err := e.repo.GetCredentialByUID(ctx, o.Row.UID)
	if err != nil || row == nil || row.Kind != CredentialKindOAuthClient || row.AccountRef != "" {
		t.Fatalf("by uid: %+v %v", row, err)
	}
	hour := "2026-12-01T00:00:00.000000000Z"
	if err := e.repo.TouchCredential(ctx, o.Row.UID, hour); err != nil {
		t.Fatal(err)
	}
	if row, _ = e.repo.GetCredentialByUID(ctx, o.Row.UID); row.LastUsedAt != hour {
		t.Fatalf("touch: %q", row.LastUsedAt)
	}
	all, err := e.repo.ListCredentials(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("list: %d rows, %v (want one of each table)", len(all), err)
	}
	if err := e.repo.RevokeCredentialRow(ctx, o.Row.UID, hour); err != nil {
		t.Fatal(err)
	}
	if row, _ = e.repo.GetCredentialByUID(ctx, o.Row.UID); row.State != "revoked" || row.Ciphertext != nil {
		t.Fatalf("revoke by uid: %+v", row)
	}
	if _, err := e.store.Open(ctx, clientGate, CredentialKindOAuthClient, ""); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("open after a revoke: %v", err)
	}
}

func TestClientSecretReplaceEndsTheOldRowAndKeyFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newCredEnv(t)
	for _, v := range []string{clientSecretValue(), clientSecretValue() + "-2"} {
		if err := e.store.Store(ctx, clientStoreInput(v)); err != nil {
			t.Fatal(err)
		}
	}
	var active, revoked int
	e.db.QueryRow(`SELECT count(*) FROM integration_client_secrets WHERE state='active'`).Scan(&active)
	e.db.QueryRow(`SELECT count(*) FROM integration_client_secrets WHERE state='revoked'`).Scan(&revoked)
	if active != 1 || revoked != 1 {
		t.Fatalf("active=%d revoked=%d", active, revoked)
	}
	if n := len(keyFilesIn(t, e.dir)); n != 1 {
		t.Fatalf("%d key files after a replace, want 1", n)
	}
}

func keyFilesIn(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	for _, n := range keyNames(t, dir) {
		if strings.HasSuffix(n, ".key") {
			out = append(out, n)
		}
	}
	return out
}

func TestSweepKeepsActiveClientKeyAndDeletesARevokedOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newCredEnv(t)
	if err := e.store.Store(ctx, clientStoreInput(clientSecretValue())); err != nil {
		t.Fatal(err)
	}
	rep, err := e.store.Sweep(ctx)
	if err != nil || len(rep.Orphans) != 0 || len(rep.Deleted) != 0 || len(rep.Missing) != 0 {
		t.Fatalf("sweep with an active client key: %+v %v", rep, err)
	}
	// The client gate is switched off at the database: its row is cleared, and
	// the sweep deletes the key file the revoked row names.
	if _, err := e.repo.SetGateState(ctx, clientGate, "revoked", "2026-12-02T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	rep, err = e.store.Sweep(ctx)
	if err != nil || len(rep.Deleted) != 1 || len(rep.Orphans) != 0 {
		t.Fatalf("sweep after the gate: %+v %v", rep, err)
	}
	if n := len(keyFilesIn(t, e.dir)); n != 0 {
		t.Fatalf("%d key files left", n)
	}
}

func TestAllowedOnAClientGateChecksTheKeyFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m := newGateEnv(t, GatedIntegrations...)
	if err := e.store.Store(ctx, clientStoreInput(clientSecretValue())); err != nil {
		t.Fatal(err)
	}
	if err := m.Allowed(ctx, clientGate); err != nil {
		t.Fatalf("allowed: %v", err)
	}
	if err := os.Chmod(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.Allowed(ctx, clientGate); !errors.Is(err, ErrIntegrationRevoked) {
		t.Fatalf("loose folder, allowed = %v", err)
	}
}

func TestStoreInputClientRules(t *testing.T) {
	acct, _ := NewAccountRef()
	sec := sealbox.NewSecret([]byte(clientSecretValue()))
	cases := []struct {
		name string
		in   StoreInput
		ok   bool
	}{
		{"client on a client gate", StoreInput{Integration: clientGate, Kind: CredentialKindOAuthClient, ScopeProfile: OAuthClientScope, Secret: sec}, true},
		{"client off a client gate", StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthClient, ScopeProfile: OAuthClientScope, Secret: sec}, false},
		{"refresh on a client gate", StoreInput{Integration: clientGate, Kind: CredentialKindOAuthRefresh, Account: acct, ScopeProfile: "google_calendar.v1", Secret: sec}, false},
		{"ai key on a client gate", StoreInput{Integration: clientGate, Kind: CredentialKindAIKey, ScopeProfile: "ai.chat", Secret: sec}, false},
		{"client with an account", StoreInput{Integration: clientGate, Kind: CredentialKindOAuthClient, Account: acct, ScopeProfile: OAuthClientScope, Secret: sec}, false},
		{"client with another scope", StoreInput{Integration: clientGate, Kind: CredentialKindOAuthClient, ScopeProfile: "google_calendar.v1", Secret: sec}, false},
	}
	for _, c := range cases {
		if got := c.in.valid(); got != c.ok {
			t.Errorf("%s: valid=%v want %v", c.name, got, c.ok)
		}
	}
}

// A grant revoke leaves the client secret and its key file alone, and removing
// the client touches nothing of the grant: the two gates are independent.
func TestGrantRevokeAndClientRemovalAreIndependent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, m, svc := clientService(t)
	acct, _ := NewAccountRef()
	if err := e.store.Store(ctx, StoreInput{Integration: "google_calendar", Kind: CredentialKindOAuthRefresh, Account: acct,
		ScopeProfile: "google_calendar.v1", Secret: sealbox.NewSecret([]byte(fakeRefresh))}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SaveClient(ctx, "google_calendar", clientTestID, sealbox.NewSecret([]byte(clientSecretValue()))); err != nil {
		t.Fatal(err)
	}
	if err := svc.SaveClient(ctx, "google_mail", clientTestID+"-m", sealbox.NewSecret([]byte(clientSecretValue()+"-m"))); err != nil {
		t.Fatal(err)
	}
	if n := len(keyFilesIn(t, e.dir)); n != 3 {
		t.Fatalf("%d key files, want 3", n)
	}
	if _, err := m.RevokeAs(ctx, "google_calendar", repository.AuditEvent{ActorType: AuditActorHuman, ActorRef: "owner", Ingress: AuditIngressInternal}); err != nil {
		t.Fatal(err)
	}
	if n := len(keyFilesIn(t, e.dir)); n != 2 {
		t.Fatalf("%d key files after a grant revoke, want the two client files", n)
	}
	if !svc.ClientState(ctx, "google_calendar").Saved {
		t.Fatal("a grant revoke removed the client")
	}
	if _, err := e.store.Open(ctx, clientGate, CredentialKindOAuthClient, ""); err != nil {
		t.Fatalf("client open after a grant revoke: %v", err)
	}
	if err := m.Allowed(ctx, "google_mail"); err != nil {
		t.Fatalf("google_mail: %v", err)
	}
	if err := svc.RemoveClient(ctx, "google_calendar"); err != nil {
		t.Fatal(err)
	}
	if n := len(keyFilesIn(t, e.dir)); n != 1 {
		t.Fatalf("%d key files after RemoveClient, want only google_mail's client", n)
	}
	if !svc.ClientState(ctx, "google_mail").Saved || svc.ClientState(ctx, "google_calendar").Saved {
		t.Fatal("RemoveClient touched another grant's client or left its own")
	}
	if err := m.Allowed(ctx, "google_mail"); err != nil {
		t.Fatalf("google_mail after removal: %v", err)
	}
}

func TestSaveClientRefusesWrongShapesAndShowsOnlyLast4(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, _, svc := clientService(t)
	sec := func(s string) sealbox.Secret { return sealbox.NewSecret([]byte(s)) }
	for name, c := range map[string]struct {
		grant, id, secret string
	}{
		"a gate that is not a grant": {"github", clientTestID, clientSecretValue()},
		"a client gate name":         {clientGate, clientTestID, clientSecretValue()},
		"an address as the id":       {"google_calendar", "pat@example.com", clientSecretValue()},
		"an empty id":                {"google_calendar", "", clientSecretValue()},
		"an empty secret":            {"google_calendar", clientTestID, ""},
	} {
		if err := svc.SaveClient(ctx, c.grant, c.id, sec(c.secret)); !errors.Is(err, ErrClientInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if svc.ClientState(ctx, "google_calendar").Saved {
		t.Fatal("a refused save left a pair")
	}
	if err := svc.SaveClient(ctx, "google_calendar", clientTestID, sec(clientSecretValue())); err != nil {
		t.Fatal(err)
	}
	st := svc.ClientState(ctx, "google_calendar")
	if !st.Saved || st.IDLast4 != clientTestID[len(clientTestID)-4:] || st.SavedAt == "" {
		t.Fatalf("state %+v", st)
	}
	// A short ID shows no characters at all.
	if err := svc.SaveClient(ctx, "zoho_mail", "abc123", sec(clientSecretValue())); err != nil {
		t.Fatal(err)
	}
	if st := svc.ClientState(ctx, "zoho_mail"); !st.Saved || st.IDLast4 != "" {
		t.Fatalf("short id state %+v", st)
	}
	// A saved client with a revoked client gate is not "Saved".
	if _, err := svc.Repo.SetGateState(ctx, clientGate, "revoked", "2026-12-02T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	if svc.ClientState(ctx, "google_calendar").Saved {
		t.Fatal("still Saved after the client gate was revoked")
	}
	if err := svc.SaveClient(ctx, "google_calendar", clientTestID, sec(clientSecretValue())); !errors.Is(err, ErrIntegrationOff) {
		t.Fatalf("save under a revoked client gate: %v", err)
	}
}

// The leak scan over every sink of the client path: logs, error texts, audit
// rows (the store's own hook), the database and the key-file names.
func TestClientPathLeaksNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, _, svc := clientService(t)
	var errTexts []byte
	note := func(err error) {
		if err != nil {
			errTexts = append(errTexts, err.Error()+"\n"...)
		}
	}
	secret := clientSecretValue()
	note(svc.SaveClient(ctx, "google_calendar", clientTestID, sealbox.NewSecret([]byte(secret))))
	note(svc.SaveClient(ctx, "google_calendar", "pat@example.com", sealbox.NewSecret([]byte(secret))))
	note(svc.SaveClient(ctx, "google_calendar", clientTestID, sealbox.NewSecret([]byte(secret+"-2"))))
	o, err := e.store.Open(ctx, clientGate, CredentialKindOAuthClient, "")
	note(err)
	errTexts = append(errTexts, strings.Join(sprintAll(o.Secret), "\n")...)
	note(svc.RemoveClient(ctx, "google_calendar"))
	note(svc.RemoveClient(ctx, "github"))
	e.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	s := leakscan.New(leakscan.Planted())
	var names, audits []byte
	for _, n := range keyNames(t, e.dir) {
		names = append(names, n...)
	}
	for _, a := range e.audit {
		audits = append(audits, a...)
	}
	sinks := map[string][]byte{"errors": errTexts, "names": names, "audit": audits}
	files, _ := os.ReadDir(e.dbDir)
	for _, f := range files {
		if f.IsDir() {
			continue // the key folder: its file names are the "names" sink
		}
		raw, _ := os.ReadFile(e.dbDir + "/" + f.Name())
		sinks["db:"+f.Name()] = raw
	}
	for name, data := range sinks {
		if len(data) == 0 && name != "names" {
			t.Fatalf("sink %s is empty: the scan proves nothing", name)
		}
		for _, f := range s.Scan(name, data) {
			t.Errorf("%s", f.String())
		}
	}
}

func TestOAuthAuditNamesAreAccepted(t *testing.T) {
	for _, a := range []string{AuditActionIntegrationConnect, AuditActionIntegrationRefresh, AuditActionIntegrationTest, AuditActionIntegrationPermissionSet} {
		ev := repository.AuditEvent{ActorType: AuditActorHuman, ActorRef: "session:abcd1234", Ingress: AuditIngressTailnet,
			Action: a, TargetRef: "credential:google_mail", Outcome: AuditOutcomeSuccess, Detail: "provider=google grant=mail reason=ok"}
		if err := validateAudit(ev); err != nil {
			t.Errorf("%s: %v", a, err)
		}
		if got := sanitizeAuditDetail(ev.Detail); got != ev.Detail {
			t.Errorf("%s: detail was changed to %q", a, got)
		}
	}
	for _, d := range []string{"client_saved", "client_removed", "client_save_failed", "client_remove_failed"} {
		if got := sanitizeAuditDetail(d); got != d {
			t.Errorf("detail %q became %q", d, got)
		}
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Each OAuth profile allows its one connection-test read and nothing else, and
// the registry has the three grants and their client gates.
func TestOAuthProfilesAllowOnlyTheConnectionTest(t *testing.T) {
	t.Parallel()
	_, m := newGateEnv(t, GatedIntegrations...)
	for _, n := range append(append([]string{}, OAuthGrants...), ClientGates()...) {
		if !m.known[n] {
			t.Errorf("%s is not registered", n)
		}
	}
	hits := 0
	next := rtFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
	})
	tok := func(context.Context) (sealbox.Secret, error) {
		return sealbox.NewSecret([]byte("fictional-access-token-0000000001")), nil
	}
	for _, tc := range []struct {
		p       Profile
		allowed string
		refused []string
	}{
		// GYST-270: the primary events read is allowed on purpose (see
		// TestCalendarProfileAllowsOnlyThePrimaryEventsRead); everything else is not.
		{GoogleCalendarProfile(), "https://www.googleapis.com/calendar/v3/users/me/calendarList/primary?fields=id", []string{
			"https://www.googleapis.com/calendar/v3/calendars/primary/events/abc",
			"https://www.googleapis.com/calendar/v3/users/me/calendarList/primary?fields=id&x=1"}},
		{GoogleMailProfile(), "https://gmail.googleapis.com/gmail/v1/users/me/profile?fields=emailAddress", []string{
			"https://gmail.googleapis.com/gmail/v1/users/me/messages/send",
			"https://gmail.googleapis.com/gmail/v1/users/me/messages"}},
		{ZohoMailProfile(), "https://mail.zohocloud.ca/api/accounts", []string{
			"https://mail.zohocloud.ca/api/accounts/1/messages",
			"https://mail.zohocloud.ca/api/accounts/1/messages/view/content",
			"https://mail.zohocloud.ca/api/accounts/1/folders/2/messages/3/content",
			"https://mail.zohocloud.ca/api/accounts/1/messages/view?folderId=2&x=1",
			"https://mail.zohocloud.ca/api/accounts/1/messages/view?folderId=2&folderId=3",
			"https://example.test/api/accounts"}},
	} {
		if err := tc.p.Validate(); err != nil {
			t.Fatalf("%s: %v", tc.p.Integration, err)
		}
		c, err := NewScopedClient(m, tc.p, tok, next)
		if err != nil {
			t.Fatal(err)
		}
		before := hits
		resp, err := c.Get(tc.allowed)
		if err != nil {
			t.Fatalf("%s allowed request: %v", tc.p.Integration, err)
		}
		resp.Body.Close()
		if hits != before+1 {
			t.Fatalf("%s: allowed request did not reach the transport", tc.p.Integration)
		}
		for _, u := range tc.refused {
			if resp, err := c.Get(u); err == nil {
				resp.Body.Close()
				t.Errorf("%s allowed %s", tc.p.Integration, u)
			}
		}
		if hits != before+1 {
			t.Errorf("%s: a refused request reached the transport", tc.p.Integration)
		}
	}
}
