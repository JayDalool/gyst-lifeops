package services

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/leakscan"
)

// GYST-325: the Zoho Mail transport of the send engine, against a fake mail
// server behind real TLS (a test CA for the fixed host, the dial sent to the
// local listener) and the fake sign-in provider of the connect tests. Nothing
// leaves the machine; every id, address and text is made up.

const (
	zohoTestID   = "1234567890"
	zohoTestFrom = "company.box@example.com"
)

type mailReq struct {
	method, path, rawQuery, host, auth, ctype string
	body                                      []byte
}

type zohoMail struct {
	mu         sync.Mutex
	srv        *httptest.Server
	pool       *x509.CertPool
	reqs       []mailReq
	accounts   string        // answer of GET /api/accounts
	postStatus int           // 0 = 200
	postBody   string        // "" = {"data":{}}
	postDelay  time.Duration // the POST answers only after this long (or when its request ends)
	echo       string        // text echoed in the answers (a planted value)
}

func (m *zohoMail) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.reqs {
		if r.method == method {
			n++
		}
	}
	return n
}

func (m *zohoMail) last(method string) mailReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.reqs) - 1; i >= 0; i-- {
		if m.reqs[i].method == method {
			return m.reqs[i]
		}
	}
	return mailReq{}
}

func (m *zohoMail) reset() { m.mu.Lock(); m.reqs = nil; m.mu.Unlock() }

func newZohoMail(t *testing.T) *zohoMail {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "GYST test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "mail.zohocloud.ca"}, DNSNames: []string{"mail.zohocloud.ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	m := &zohoMail{pool: x509.NewCertPool(), accounts: `{"data":[{"accountId":"` + zohoTestID + `","primaryEmailAddress":"` + zohoTestFrom + `"}]}`}
	m.pool.AddCert(caCert)
	m.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.reqs = append(m.reqs, mailReq{r.Method, r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), b})
		accounts, status, body, delay, echo := m.accounts, m.postStatus, m.postBody, m.postDelay, m.echo
		m.mu.Unlock()
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, accounts)
			return
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status == 0 {
			status = 200
		}
		if body == "" {
			// A well-formed answer that echoes what it was given, as a careless provider may.
			e, _ := json.Marshal(echo + r.Header.Get("Authorization") + string(b))
			body = `{"data":{"echo":` + string(e) + `}}`
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	m.srv.Config.ErrorLog = log.New(io.Discard, "", 0) // a refused handshake is the point of one test
	m.srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	m.srv.StartTLS()
	t.Cleanup(m.srv.Close)
	return m
}

// transport dials the fake whatever the host; trusted says whether it knows the test CA.
func (m *zohoMail) transport(trusted bool) *http.Transport {
	cfg := &tls.Config{}
	if trusted {
		cfg.RootCAs = m.pool
	}
	addr := m.srv.Listener.Addr().String()
	return &http.Transport{TLSClientConfig: cfg, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
}

// zohoRouter sends the mail host to the fake mail server (once live) and
// everything else, the sign-in refresh included, to the fake provider.
type zohoRouter struct {
	idp  *fakeIdP
	mail http.RoundTripper
	live bool
	// afterAccounts runs when the accounts answer has been read to its end.
	afterAccounts func()
	// postErr is returned for a POST as if the connection broke after it left.
	postErr error
}

type eofHook struct {
	io.ReadCloser
	fn func()
}

func (b *eofHook) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF && b.fn != nil {
		fn := b.fn
		b.fn = nil
		fn()
	}
	return n, err
}

func (r *zohoRouter) RoundTrip(req *http.Request) (*http.Response, error) {
	if !r.live || req.URL.Host != "mail.zohocloud.ca" {
		return r.idp.RoundTrip(req)
	}
	if req.Method == http.MethodPost && r.postErr != nil {
		return nil, r.postErr
	}
	resp, err := r.mail.RoundTrip(req)
	if err == nil && req.Method == http.MethodGet && r.afterAccounts != nil {
		resp.Body = &eofHook{ReadCloser: resp.Body, fn: r.afterAccounts}
	}
	return resp, err
}

type zohoSendEnv struct {
	*oauthEnv
	mail   *zohoMail
	router *zohoRouter
	sender *ZohoMailSender
	ref    string
}

func newZohoSendEnv(t *testing.T) *zohoSendEnv {
	t.Helper()
	env := newOAuthEnv(t)
	mail := newZohoMail(t)
	router := &zohoRouter{idp: env.idp, mail: mail.transport(true)}
	env.oc.Next = router
	if err := env.connectAs(t, IntegrationZohoMail, LabelCompany, zohoTestID); err != nil {
		t.Fatal(err)
	}
	router.live = true
	acct, err := env.svc.Repo.GetAccountByLabel(context.Background(), IntegrationZohoMail, LabelCompany)
	if err != nil || acct == nil {
		t.Fatalf("company account: %v", err)
	}
	z := &zohoSendEnv{oauthEnv: env, mail: mail, router: router, sender: NewZohoMailSender(env.oc), ref: acct.AccountRef}
	z.setMode(t, "ask")
	return z
}

// connect connects the company label to the account the fake sign-in
// provider knows by identity; the mail fake is bypassed while it does.
func (z *zohoSendEnv) connect(t *testing.T, identity string) {
	t.Helper()
	z.router.live = false
	defer func() { z.router.live = true }()
	if err := z.connectAs(t, IntegrationZohoMail, LabelCompany, identity); err != nil {
		t.Fatal(err)
	}
}

func (z *zohoSendEnv) setMode(t *testing.T, mode string) {
	t.Helper()
	if ok, err := z.svc.Repo.SetAccountWriteMode(context.Background(), IntegrationZohoMail, z.ref, mode, "2026-12-22T10:00:00.000000000Z"); err != nil || !ok {
		t.Fatalf("set mode: %v %v", ok, err)
	}
}

func (z *zohoSendEnv) mode(t *testing.T) string {
	t.Helper()
	a, err := z.svc.Repo.GetAccountByLabel(context.Background(), IntegrationZohoMail, LabelCompany)
	if err != nil || a == nil {
		t.Fatalf("account: %v", err)
	}
	return a.WriteMode
}

var zohoMsg = MailMessage{To: []string{"pat@example.com"}, Subject: "Example meeting time", Body: "Hello, can we meet at 10:00?"}

// c2: the request shape, the host, TLS verification with the test CA, and the
// existing sign-in (the access value came from refreshing the stored row).
func TestZohoSendRequestShapeOverVerifiedTLS(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	z := newZohoSendEnv(t)
	if err := z.sender.Send(context.Background(), zohoMsg); err != nil {
		t.Fatal(err)
	}
	if len(z.mail.reqs) != 2 || z.mail.reqs[0].method != "GET" || z.mail.reqs[0].path != "/api/accounts" || z.mail.reqs[1].method != "POST" ||
		z.mail.reqs[1].path != "/api/accounts/"+zohoTestID+"/messages" {
		t.Fatalf("requests %+v", z.mail.reqs)
	}
	for _, r := range z.mail.reqs {
		if r.host != "mail.zohocloud.ca" || r.rawQuery != "" || !strings.HasPrefix(r.auth, "Zoho-oauthtoken acc-") {
			t.Errorf("request %+v", r)
		}
	}
	if z.idp.refreshCall == 0 {
		t.Error("the access value did not come from a refresh of the stored sign-in")
	}
	var m map[string]string
	if err := json.Unmarshal(z.mail.last("POST").body, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"fromAddress": zohoTestFrom, "toAddress": "pat@example.com",
		"subject": zohoMsg.Subject, "content": zohoMsg.Body, "mailFormat": "plaintext"}
	if len(m) != len(want) {
		t.Fatalf("body %v", m)
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q", k, m[k])
		}
	}
}

// c2: an untrusted certificate fails the handshake; the server sees nothing and
// the sender refuses.
func TestZohoSendUntrustedCertificateIsRefusedWithNoRequest(t *testing.T) {
	t.Parallel()
	z := newZohoSendEnv(t)
	z.router.mail = z.mail.transport(false)
	if err := z.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) {
		t.Fatalf("err %v", err)
	}
	if len(z.mail.reqs) != 0 {
		t.Fatalf("%d requests reached the server", len(z.mail.reqs))
	}
}

// c1: the saved sign-in is the vault row. Without it, or with the grant revoked,
// nothing is sent and nothing reaches the server.
func TestZohoSendNeedsTheVaultRowAndTheGate(t *testing.T) {
	t.Parallel()
	z := newZohoSendEnv(t)
	if !z.sender.Allowed(context.Background()) {
		t.Fatal("gate closed with a connected account in ask mode")
	}
	z.router.live = true
	z.gate.latch(IntegrationZohoMail)
	if z.sender.Allowed(context.Background()) {
		t.Error("gate open after revoke")
	}
	if err := z.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) || len(z.mail.reqs) != 0 {
		t.Fatalf("revoked: %v, %d requests", err, len(z.mail.reqs))
	}

	z2 := newZohoSendEnv(t)
	if err := z2.store.Remove(context.Background(), IntegrationZohoMail, CredentialKindOAuthRefresh, z2.ref); err != nil {
		t.Fatal(err)
	}
	if z2.sender.Allowed(context.Background()) {
		t.Error("gate open with no saved sign-in")
	}
	if err := z2.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) || len(z2.mail.reqs) != 0 {
		t.Fatalf("removed: %v, %d requests", err, len(z2.mail.reqs))
	}
}

// c2: only the company mailbox. A different account id, or no stored ref, refuses with no POST.
func TestZohoSendOnlyFromTheConnectedCompanyAccount(t *testing.T) {
	t.Parallel()
	z := newZohoSendEnv(t)
	z.mail.accounts = `{"data":[{"accountId":"9999999999","primaryEmailAddress":"other.box@example.com"}]}`
	if err := z.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) || z.mail.count("POST") != 0 {
		t.Fatalf("other account: %v, %d POSTs", err, z.mail.count("POST"))
	}
	if z.mail.count("GET") != 1 {
		t.Fatalf("%d GETs", z.mail.count("GET"))
	}

	z3 := newZohoSendEnv(t)
	if _, err := z3.db.Exec(`UPDATE integration_connections SET external_ref = NULL WHERE account_ref = ?`, z3.ref); err != nil {
		t.Fatal(err)
	}
	if err := z3.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) || len(z3.mail.reqs) != 0 {
		t.Fatalf("no ref: %v, %d requests", err, len(z3.mail.reqs))
	}
}

// The account id is read the way the connect step reads it: a JSON string or a
// number, trimmed. Any other form refuses with no POST.
func TestZohoSendAccountIdFormsMatchTheConnectStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		id   string
		sent bool
	}{
		"string": {`"1234567890"`, true}, "number": {`1234567890`, true}, "spaced string": {`" 1234567890 "`, true},
		"other digits": {`"1234567891"`, false}, "bool": {`true`, false}, "list": {`["1234567890"]`, false}, "object": {`{"a":1}`, false},
		"null": {`null`, false}, "float": {`1234567890.5`, false}, "text": {`"abc"`, false},
	} {
		z := newZohoSendEnv(t)
		z.mail.accounts = `{"data":[{"accountId":` + tc.id + `,"primaryEmailAddress":"` + zohoTestFrom + `"}]}`
		err := z.sender.Send(context.Background(), zohoMsg)
		if tc.sent && err != nil || !tc.sent && (!errors.Is(err, ErrMailRefused) || z.mail.count("POST") != 0) {
			t.Errorf("%s: err %v, %d POSTs", name, err, z.mail.count("POST"))
		}
	}
}

// The outcome mapping, with exactly one POST each time.
func TestZohoSendOutcomeMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		body   string
		want   string // "sent", "refused" or "unknown"
	}{
		{200, "", "sent"}, {201, "{}", "sent"}, {202, "{}", "unknown"},
		{400, "{}", "refused"}, {401, "{}", "refused"}, {403, "{}", "refused"}, {404, "{}", "refused"}, {429, "{}", "refused"},
		{500, "{}", "unknown"}, {302, "", "unknown"}, {200, "not json", "unknown"},
	} {
		z := newZohoSendEnv(t)
		z.mail.postStatus, z.mail.postBody = tc.status, tc.body
		err := z.sender.Send(context.Background(), zohoMsg)
		got := "unknown"
		switch {
		case err == nil:
			got = "sent"
		case errors.Is(err, ErrMailRefused):
			got = "refused"
		}
		if got != tc.want || z.mail.count("POST") != 1 {
			t.Errorf("%d %q: %s (%v), %d POSTs, want %s", tc.status, tc.body, got, err, z.mail.count("POST"), tc.want)
		}
	}
	// A timeout after the POST left is unknown, never refused.
	z := newZohoSendEnv(t)
	z.mail.postDelay = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := z.sender.Send(ctx, zohoMsg); err == nil || errors.Is(err, ErrMailRefused) || z.mail.count("POST") != 1 {
		t.Fatalf("timeout: %v, %d POSTs", err, z.mail.count("POST"))
	}
}

// One recipient per send: a list is refused with a clear error, before any request.
func TestZohoSendRefusesSeveralRecipientsWithNoRequest(t *testing.T) {
	t.Parallel()
	z := newZohoSendEnv(t)
	for name, m := range map[string]MailMessage{
		"two to": {To: []string{"a@example.com", "b@example.com"}, Subject: "s", Body: "b"},
		"cc":     {To: []string{"a@example.com"}, Cc: []string{"b@example.com"}, Subject: "s", Body: "b"},
		"bcc":    {To: []string{"a@example.com"}, Bcc: []string{"b@example.com"}, Subject: "s", Body: "b"},
		"none":   {Subject: "s", Body: "b"},
	} {
		err := z.sender.Send(context.Background(), m)
		if !errors.Is(err, ErrMailRefused) || !errors.Is(err, ErrMailOneRecipient) || !strings.Contains(err.Error(), "one recipient per send in this version") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(z.mail.reqs) != 0 {
		t.Fatalf("%d requests", len(z.mail.reqs))
	}
}

// A gate revoke between the accounts read and the POST: the scoped client stops
// the POST, so 0 POSTs reach the server and the answer is a definite refusal. A
// connection that breaks after the POST left is unknown, never refused.
func TestZohoSendRefusalBetweenGetAndPostAndCancelAfterIt(t *testing.T) {
	t.Parallel()
	z := newZohoSendEnv(t)
	z.router.afterAccounts = func() { z.gate.latch(IntegrationZohoMail) }
	if err := z.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) {
		t.Fatalf("revoked between: %v", err)
	}
	if z.mail.count("GET") != 1 || z.mail.count("POST") != 0 {
		t.Fatalf("GETs %d POSTs %d", z.mail.count("GET"), z.mail.count("POST"))
	}

	z = newZohoSendEnv(t)
	z.router.postErr = context.Canceled
	err := z.sender.Send(context.Background(), zohoMsg)
	if err == nil || errors.Is(err, ErrMailRefused) {
		t.Fatalf("cancel after the request left must be unknown, got %v", err)
	}
}

// c1: nothing planted reaches a log line, an error text, an audit row or any
// table, for a sent, a refused (the fake echoes the auth header and its input
// back) and an unknown send. Planted: the saved sign-in, the client secret, the
// access value, the from address, the recipients, the subject and the body.
func TestZohoSendLeaksNothingPlanted(t *testing.T) {
	t.Parallel()
	classes := append(leakscan.Planted(),
		leakscan.Class{Name: "from_address", Value: "fictional.company.sender.0021@leakscan-only.test"},
		leakscan.Class{Name: "recipient", Value: "fictional.recipient.0022@leakscan-only.test"},
		leakscan.Class{Name: "subject", Value: "Fictional planted subject words 0023"},
		leakscan.Class{Name: "body", Value: "Fictional planted body words 0024 here"})
	msg := MailMessage{To: []string{"fictional.recipient.0022@leakscan-only.test"}, Subject: "Fictional planted subject words 0023", Body: "Fictional planted body words 0024 here"}
	for name, status := range map[string]int{"sent": 200, "refused": 401, "unknown": 500} {
		z := newZohoSendEnv(t)
		z.mail.accounts = `{"data":[{"accountId":"` + zohoTestID + `","primaryEmailAddress":"fictional.company.sender.0021@leakscan-only.test"}]}`
		z.mail.postStatus = status
		z.mail.echo = msg.Subject + msg.Body + msg.To[0]
		err := z.sender.Send(context.Background(), msg)
		access := strings.TrimPrefix(z.mail.last("POST").auth, "Zoho-oauthtoken ")
		if !strings.HasPrefix(access, "acc-") {
			t.Fatalf("%s: no access value on the POST", name)
		}
		sinks := map[string][]byte{"log": z.logs.Bytes(), "tables": dumpAll(t, z.oauthEnv)}
		if err != nil {
			sinks["error"] = []byte(err.Error())
		}
		sc := leakscan.New(classes)
		for sink, data := range sinks {
			for _, f := range sc.Scan(name+"/"+sink, data) {
				t.Errorf("%s", f.String())
			}
			if bytes.Contains(data, []byte(access)) {
				t.Errorf("%s/%s holds the access value", name, sink)
			}
		}
	}
}

// Reconnecting the company label to another Zoho account puts the send
// permission back to off; the same account keeps it; disconnect then connect
// starts at off.
func TestZohoReconnectResetsTheSendPermissionOnlyForAnotherAccount(t *testing.T) {
	t.Parallel()
	z := newZohoSendEnv(t)
	z.connect(t, zohoTestID)
	if z.mode(t) != "ask" || !z.sender.Allowed(context.Background()) {
		t.Fatalf("same account reconnect lost the mode: %s", z.mode(t))
	}
	z.connect(t, "5550001112")
	if z.mode(t) != "off" || z.sender.Allowed(context.Background()) {
		t.Fatalf("another account kept the mode: %s", z.mode(t))
	}
	z.setMode(t, "ask")
	if err := z.oc.Disconnect(context.Background(), IntegrationZohoMail, LabelCompany, actorFor()); err != nil {
		t.Fatal(err)
	}
	z.connect(t, "5550001112")
	if z.mode(t) != "off" {
		t.Fatalf("a fresh connect started at %s", z.mode(t))
	}
	a, err := z.svc.Repo.GetAccountByLabel(context.Background(), IntegrationZohoMail, LabelCompany)
	if err != nil || a == nil || a.AccountRef == z.ref {
		t.Fatalf("a new row with a new ref was expected: %v", err)
	}
	z.ref = a.AccountRef
	z.mail.reset()
	// A connect swapped the account behind the sign-in: even forced to ask, the
	// server's account (zohoTestID) is no longer the connected one.
	z.setMode(t, "ask")
	if err := z.sender.Send(context.Background(), zohoMsg); !errors.Is(err, ErrMailRefused) || z.mail.count("POST") != 0 {
		t.Fatalf("send after swap: %v, %d POSTs", err, z.mail.count("POST"))
	}
}

// The gate is true only with ask, a live sign-in, the grant on and no reconnect
// or missing-scope state.
func TestZohoMailGateConditions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if NewZohoMailSender(newOAuthEnv(t).oc).Allowed(ctx) {
		t.Error("open with no company account")
	}
	z := newZohoSendEnv(t)
	if !z.sender.Allowed(ctx) {
		t.Fatal("closed in ask mode")
	}
	z.setMode(t, "off")
	if z.sender.Allowed(ctx) {
		t.Error("open in off mode")
	}
	z.setMode(t, "ask")
	for _, outcome := range []string{testReconnect, testScope} {
		if err := z.svc.Repo.SetAccountStatus(ctx, IntegrationZohoMail, z.ref, outcome, "token_error", "2026-12-22T10:00:00.000000000Z"); err != nil {
			t.Fatal(err)
		}
		if z.sender.Allowed(ctx) {
			t.Errorf("open with outcome %s", outcome)
		}
	}
	if err := z.svc.Repo.SetAccountStatus(ctx, IntegrationZohoMail, z.ref, testUnreach, "provider_unreachable", "2026-12-22T10:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	if !z.sender.Allowed(ctx) {
		t.Error("closed while only unreachable")
	}
	z.gate.latch(IntegrationZohoMail)
	if z.sender.Allowed(ctx) {
		t.Error("open with the grant revoked")
	}
}

// The send profile has exactly two operations; anything else is refused before a connection.
func TestZohoSendProfileScope(t *testing.T) {
	t.Parallel()
	p := ZohoMailSendProfile()
	if len(p.Ops) != 2 || p.Ops[0].Method != http.MethodGet || p.Ops[0].Path != "/api/accounts" || p.Ops[1].Method != http.MethodPost ||
		p.Ops[1].Path != "/api/accounts/{accountId}/messages" || p.Ops[0].Host != "mail.zohocloud.ca" || p.Ops[1].Host != "mail.zohocloud.ca" {
		t.Fatalf("profile %+v", p.Ops)
	}
	for _, op := range p.Ops {
		if len(op.Query) != 0 {
			t.Errorf("query names on send profile %s %s", op.Method, op.Path)
		}
	}
	// The read profile (GYST-308) allows exactly four query names, and only on messages/view.
	for _, op := range ZohoMailProfile().Ops {
		if op.Method != http.MethodGet {
			t.Errorf("the read-only profile has %s", op.Method)
		}
		want := []string(nil)
		if op.Path == "/api/accounts/{accountId}/messages/view" {
			want = []string{"folderId", "start", "limit", "status"}
		}
		if !reflect.DeepEqual(op.Query, want) {
			t.Errorf("read profile query names on %s = %v, want %v", op.Path, op.Query, want)
		}
	}
	env := newOAuthEnv(t)
	hits := 0
	next := roundTripCount(func(*http.Request) (*http.Response, error) {
		hits++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}}, nil
	})
	c, err := NewScopedClient(env.gate, p, fixedAccess("acc-1"), next)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, url string, hdr map[string]string) error {
		req, err := http.NewRequest(method, url, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}
	for name, tc := range map[string]struct{ method, url string }{
		"other host":     {"POST", "https://mail.zoho.com/api/accounts/1/messages"},
		"port":           {"POST", "https://mail.zohocloud.ca:8443/api/accounts/1/messages"},
		"http":           {"POST", "http://mail.zohocloud.ca/api/accounts/1/messages"},
		"put":            {"PUT", "https://mail.zohocloud.ca/api/accounts/1/messages"},
		"delete":         {"DELETE", "https://mail.zohocloud.ca/api/accounts/1/messages"},
		"message id":     {"POST", "https://mail.zohocloud.ca/api/accounts/1/messages/2"},
		"query":          {"POST", "https://mail.zohocloud.ca/api/accounts/1/messages?isSchedule=true"},
		"accounts post":  {"POST", "https://mail.zohocloud.ca/api/accounts"},
		"encoded id":     {"POST", "https://mail.zohocloud.ca/api/accounts/1%2f2/messages"},
		"dot segment":    {"POST", "https://mail.zohocloud.ca/api/accounts/../messages"},
		"folders":        {"GET", "https://mail.zohocloud.ca/api/accounts/1/folders"},
		"accounts query": {"GET", "https://mail.zohocloud.ca/api/accounts?x=1"},
	} {
		if err := do(tc.method, tc.url, nil); !errors.Is(err, ErrScopeRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := do("POST", "https://mail.zohocloud.ca/api/accounts/1/messages", map[string]string{"Authorization": "Zoho-oauthtoken mine"}); !errors.Is(err, ErrScopeRefused) {
		t.Errorf("caller-set auth header: %v", err)
	}
	if hits != 0 {
		t.Fatalf("%d refused requests reached the transport", hits)
	}
	if err := do("POST", "https://mail.zohocloud.ca/api/accounts/1/messages", nil); err != nil || hits != 1 {
		t.Fatalf("the allowed POST: %v, %d hits", err, hits)
	}
}

type roundTripCount func(*http.Request) (*http.Response, error)

func (f roundTripCount) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
