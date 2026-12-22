package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/leakscan"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// GYST-291 test harness: a fake Google and Zoho behind the connector's Next
// transport, so no test touches the network. Every address, id, code and token
// is made up.

const (
	testBase    = "https://box.tail1234.ts.net:3443"
	testSession = "sess-hash-0001"
	testClient  = "cid-0123456789.apps.example"
)

// fakeIdP answers the token endpoints and the three identity reads. codes maps
// an authorization code to the identity the account behind it has.
type fakeIdP struct {
	mu               sync.Mutex
	codes            map[string]string
	refreshOf        map[string]string // refresh token -> identity
	tokenCalls       int
	refreshCall      int
	probeCalls       int
	lastRedir        string
	lastVerif        string
	lastForm         url.Values
	scope            string // "" = the registry's own
	noRefresh        bool
	noAccess         bool   // the code answer leaves access_token out
	omitScope        bool   // the scope key is completely absent from the code answer
	nullScope        bool   // the scope key is JSON null
	emptyScope       bool   // the scope key is present and ""
	probeNoID        bool   // the Zoho accounts read answers 200 with no accountId
	omitRefreshScope bool   // the refresh answer leaves the scope key out (GYST-270)
	rotate           bool   // the refresh answer carries a new refresh token
	tokenStatus      int    // 0 = 200
	tokenErr         string // error code to send with tokenStatus
	echo             string // text echoed in every error body (a planted address)
	probeStatus      int
	huge             bool
	seq              int
}

func newFakeIdP() *fakeIdP {
	return &fakeIdP{codes: map[string]string{}, refreshOf: map[string]string{}}
}

func (f *fakeIdP) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}, Request: req}, nil
	}
	host, path := req.URL.Host, req.URL.Path
	if req.Method == http.MethodPost && path != "" && (host == "oauth2.googleapis.com" || host == "accounts.zohocloud.ca") {
		body, _ := io.ReadAll(req.Body)
		form, _ := url.ParseQuery(string(body))
		f.lastForm = form
		f.tokenCalls++
		if f.huge {
			return reply(200, `{"access_token":"`+strings.Repeat("a", 2<<20)+`"}`)
		}
		if f.tokenStatus != 0 {
			return reply(f.tokenStatus, fmt.Sprintf(`{"error":%q,"error_description":%q}`, f.tokenErr, f.echo))
		}
		scope := f.scope
		if scope == "" {
			if host == "accounts.zohocloud.ca" {
				scope = strings.Join(scopesZohoMail, " ")
			} else if strings.HasPrefix(form.Get("code"), "cal") || (form.Get("grant_type") == "refresh_token" && strings.Contains(form.Get("refresh_token"), "-cal")) {
				// A refresh answer lists the scopes of the grant it belongs to: a calendar
				// refresh credential is "<planted>-cal<code>" (GYST-270 checks it).
				scope = strings.Join(scopesGoogleCalendar, " ")
			} else {
				scope = strings.Join(scopesGoogleMail, " ")
			}
		}
		f.seq++
		if form.Get("grant_type") == "refresh_token" {
			f.refreshCall++
			id, ok := f.refreshOf[form.Get("refresh_token")]
			if !ok {
				return reply(400, fmt.Sprintf(`{"error":"invalid_grant","error_description":%q}`, f.echo))
			}
			ans := map[string]any{"access_token": fmt.Sprintf("acc-%d", f.seq), "expires_in": 3600, "token_type": "Bearer", "scope": scope}
			if f.omitRefreshScope {
				delete(ans, "scope")
			}
			if f.rotate {
				next := fmt.Sprintf("%s-rot%d", form.Get("refresh_token"), f.seq)
				f.refreshOf[next] = id
				ans["refresh_token"] = next
			}
			b, _ := json.Marshal(ans)
			return reply(200, string(b))
		}
		f.lastRedir, f.lastVerif = form.Get("redirect_uri"), form.Get("code_verifier")
		id, ok := f.codes[form.Get("code")]
		if !ok {
			return reply(400, fmt.Sprintf(`{"error":"invalid_grant","error_description":%q}`, f.echo))
		}
		ans := map[string]any{"access_token": "acc-" + form.Get("code"), "expires_in": 3600, "token_type": "Bearer", "scope": scope}
		if f.omitScope {
			delete(ans, "scope")
		}
		if f.emptyScope {
			ans["scope"] = ""
		}
		if f.nullScope {
			ans["scope"] = nil
		}
		if f.noAccess {
			delete(ans, "access_token")
		}
		if !f.noRefresh {
			rt := leakscan.Planted()[1].Value + "-" + form.Get("code")
			f.refreshOf[rt] = id
			ans["refresh_token"] = rt
		}
		b, _ := json.Marshal(ans)
		return reply(200, string(b))
	}
	if req.Method == http.MethodGet {
		f.probeCalls++
		if f.probeStatus != 0 {
			return reply(f.probeStatus, fmt.Sprintf(`{"error":%q}`, f.echo))
		}
		tok := strings.TrimPrefix(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), "Zoho-oauthtoken ")
		id := f.identityOf(tok)
		switch {
		case host == "www.googleapis.com" && path == "/calendar/v3/users/me/calendarList/primary":
			return reply(200, fmt.Sprintf(`{"id":%q}`, id))
		case host == "gmail.googleapis.com" && path == "/gmail/v1/users/me/profile":
			return reply(200, fmt.Sprintf(`{"emailAddress":%q}`, id))
		case host == "mail.zohocloud.ca" && path == "/api/accounts":
			if f.probeNoID {
				return reply(200, `{"data":[{"displayName":"x"}]}`)
			}
			return reply(200, fmt.Sprintf(`{"data":[{"accountId":%q}]}`, id))
		}
	}
	return reply(404, `{}`)
}

// identityOf finds the identity behind an access token "acc-<code>"; a token
// from a refresh ("acc-<n>") belongs to the last identity seen.
func (f *fakeIdP) identityOf(tok string) string {
	if id, ok := f.codes[strings.TrimPrefix(tok, "acc-")]; ok {
		return id
	}
	for _, id := range f.refreshOf {
		return id
	}
	return ""
}

type oauthEnv struct {
	*credEnv
	gate *Integrations
	svc  *Service
	oc   *OAuthConnector
	idp  *fakeIdP
	now  time.Time
	logs *bytes.Buffer
	n    int
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	t.Helper()
	e, gate := newGateEnv(t, GatedIntegrations...)
	env := &oauthEnv{credEnv: e, gate: gate, idp: newFakeIdP(), now: e.store.Now(), logs: &bytes.Buffer{}}
	env.svc = &Service{Clock: clock.Clock{Now: func() time.Time { return env.now }, Loc: time.UTC}, Repo: e.repo, Gate: gate}
	oc, err := NewOAuthConnector(env.svc, testBase, "ca")
	if err != nil {
		t.Fatal(err)
	}
	oc.Next = env.idp
	// The duplicate and lock tests need a second Google label. The live registry
	// lists only "main" in C1a, so this test registry widens it (the callback
	// path under test is the real one).
	for g, p := range oc.Providers {
		if p.Family == providerGoogle {
			p.Labels = []string{LabelMain, LabelSecond}
			oc.Providers[g] = p
		}
	}
	oc.Logger = slog.New(slog.NewTextHandler(env.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	oc.States = NewOAuthStates(func() time.Time { return env.now })
	env.oc = oc
	for _, g := range OAuthGrants {
		if err := env.svc.SaveClient(context.Background(), g, testClient, sealbox.NewSecret([]byte(leakscan.Planted()[10].Value))); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

func actorFor() repository.AuditEvent {
	return repository.AuditEvent{ActorType: AuditActorHuman, ActorRef: "session:abcd1234", Ingress: AuditIngressTailnet, RequestID: "0a1b2c3d4e5f6071"}
}

// connectAs runs Start then Callback for an account whose provider identity is
// identity, and returns the callback's error.
func (env *oauthEnv) connectAs(t *testing.T, grant, label, identity string) error {
	t.Helper()
	state, p := env.start(t, grant, label)
	env.n++
	code := fmt.Sprintf("code%d", env.n)
	if grant == IntegrationGoogleCalendar {
		code = "cal" + code
	}
	env.idp.mu.Lock()
	env.idp.codes[code] = identity
	env.idp.mu.Unlock()
	_, err := env.oc.Callback(context.Background(), env.callbackIn(p, state, code))
	return err
}

func (env *oauthEnv) callbackIn(p OAuthProvider, state, code string) CallbackInput {
	return CallbackInput{Family: p.Family, State: state, Code: code, AccountsServer: p.AccountsServer, SessionHash: testSession, Actor: actorFor()}
}

// start returns the raw state of a fresh consent URL.
func (env *oauthEnv) start(t *testing.T, grant, label string) (string, OAuthProvider) {
	t.Helper()
	to, err := env.oc.Start(context.Background(), StartInput{Grant: grant, Label: label, SessionHash: testSession, Actor: actorFor()})
	if err != nil {
		t.Fatalf("start %s %s: %v", grant, label, err)
	}
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("state"), env.oc.Providers[grant]
}

// snapshot is every row and file a connect may change: the account rows, the
// credential rows (uid, generation, key id, state) and the key-file names.
func (env *oauthEnv) snapshot(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT integration, account_ref, COALESCE(account_label,''), COALESCE(external_ref,''), COALESCE(last_test_outcome,''), updated_at FROM integration_connections ORDER BY 1,2`,
		`SELECT uid, integration, account_ref, generation, key_id, state FROM integration_credentials ORDER BY uid`,
	} {
		rows, err := env.db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, vals...)
		}
		rows.Close()
	}
	es, _ := os.ReadDir(env.dir)
	var names []string
	for _, f := range es {
		names = append(names, f.Name())
	}
	sort.Strings(names)
	b.WriteString(strings.Join(names, ","))
	return b.String()
}

func (env *oauthEnv) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := env.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func challengeOf(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

var (
	refPattern    = regexp.MustCompile(`^h1:[0-9a-f]{64}$`)
	connectDetail = regexp.MustCompile(`^(ok scope_unreported|ok|denied|duplicate_account|match_unavailable|scope_mismatch|scope_unreported|incomplete_answer|state_invalid|exchange_failed|probe_failed|store_failed|gate_off|not_configured)( account=(main|second|company))?$`)
)

func mustSecret(t *testing.T, env *oauthEnv) sealbox.Secret {
	t.Helper()
	return sealbox.NewSecret([]byte("fictional-client-secret-for-token-errors"))
}

// dumpAll renders every row of every table as text, for the leak scan.
func dumpAll(t *testing.T, env *oauthEnv) []byte {
	t.Helper()
	var out bytes.Buffer
	names, err := env.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for names.Next() {
		var n string
		names.Scan(&n)
		tables = append(tables, n)
	}
	names.Close()
	for _, tb := range tables {
		rows, err := env.db.Query(`SELECT * FROM "` + tb + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rows.Scan(ptrs...)
			for _, v := range vals {
				switch x := v.(type) {
				case []byte:
					out.Write(x)
				default:
					fmt.Fprint(&out, x)
				}
				out.WriteByte('|')
			}
			out.WriteByte('\n')
		}
		rows.Close()
	}
	return out.Bytes()
}
