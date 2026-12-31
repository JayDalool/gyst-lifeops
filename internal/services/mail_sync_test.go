package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/providers/zoho"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// GYST-308 tests. A fictional Zoho Mail answers the account, folder and message
// list reads behind the connector's Next transport; every subject, name, address
// and id is made up. Q1 is option A (count only, not yet answered by Jay), so no test expects mail text anywhere.

const (
	zohoHost    = "mail.zohocloud.ca"
	mailAccount = "1000000000001"
	inboxID     = "2000000000001"
	sentID      = "2000000000002"
	plantedSubj = "FICTIONAL-SUBJECT-5521"
	plantedName = "Fictional Sender Name"
)

// mailFake answers the three Zoho reads itself and hands every other request
// (token calls) to the shared fake provider.
type mailFake struct {
	inner http.RoundTripper
	mu    sync.Mutex

	armed        bool // false while the connect's own accounts probe runs
	unread       int  // unread messages in the Inbox
	allRows      int  // rows an all-status list returns (GYST-323), 0 means unread
	sentRows     int  // messages in the Sent folder
	noInbox      bool
	noSent       bool
	override     map[string]fakeAnswer // by "accounts", "folders", "list": a forced answer
	log          []string              // method and path+query of every Zoho call
	methods      map[string]int
	authz        []string
	listCalls    int
	sentListed   int
	listStatuses []string
}

type fakeAnswer struct {
	status int
	body   string
	err    error
}

func (f *mailFake) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	armed := f.armed
	f.mu.Unlock()
	if req.URL.Host != zohoHost || !armed {
		return f.inner.RoundTrip(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, req.Method+" "+req.URL.Path+"?"+req.URL.RawQuery)
	f.methods[req.Method]++
	f.authz = append(f.authz, req.Header.Get("Authorization"))
	reply := func(a fakeAnswer, def string) (*http.Response, error) {
		if a.err != nil {
			return nil, a.err
		}
		status, body := a.status, a.body
		if status == 0 {
			status = 200
		}
		if body == "" {
			body = def
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}, Request: req}, nil
	}
	switch {
	case req.URL.Path == "/api/accounts":
		return reply(f.override["accounts"], fmt.Sprintf(`{"status":{"code":200,"description":"success"},"data":[{"accountId":%q,"displayName":%q}]}`, mailAccount, plantedName))
	case strings.HasSuffix(req.URL.Path, "/folders"):
		var rows []string
		if !f.noInbox {
			rows = append(rows, fmt.Sprintf(`{"folderId":%q,"folderName":"Inbox","folderType":"Inbox"}`, inboxID))
		}
		if !f.noSent {
			rows = append(rows, fmt.Sprintf(`{"folderId":%q,"folderName":"Sent","folderType":"Sent"}`, sentID))
		}
		rows = append(rows, `{"folderId":"2000000000009","folderName":"Drafts","folderType":"Drafts"}`)
		return reply(f.override["folders"], `{"status":{"code":200},"data":[`+strings.Join(rows, ",")+`]}`)
	case strings.HasSuffix(req.URL.Path, "/messages/view"):
		f.listCalls++
		q := req.URL.Query()
		f.listStatuses = append(f.listStatuses, q.Get("status"))
		total := f.unread
		if q.Get("status") == "all" && f.allRows > 0 {
			total = f.allRows
		}
		if q.Get("folderId") == sentID {
			f.sentListed++
			total = f.sentRows
		}
		start, _ := strconv.Atoi(q.Get("start"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		n := total - (start - 1)
		if n < 0 {
			n = 0
		}
		if n > limit {
			n = limit
		}
		var items []string
		for i := 0; i < n; i++ {
			items = append(items, fmt.Sprintf(`{"messageId":"%d","subject":%q,"sender":%q,"fromAddress":%q,"toAddress":%q,"summary":%q,"receivedTime":%q,"status":"0","hasAttachment":"1","threadId":"7"}`,
				start+i, plantedSubj, plantedName, plantedAddr, plantedAddr, "snippet "+plantedAddr, strconv.FormatInt(1766400000000-int64(i)*60000, 10)))
		}
		return reply(f.override["list"], `{"status":{"code":200,"description":"success"},"data":[`+strings.Join(items, ",")+`]}`)
	}
	return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}, Request: req}, nil
}

func (f *mailFake) force(kind string, a fakeAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a.status == 0 && a.body == "" && a.err == nil {
		delete(f.override, kind)
		return
	}
	f.override[kind] = a
}

func (f *mailFake) set(fn func(*mailFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *mailFake) listsMade() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

type mailEnv struct {
	*oauthEnv
	fake   *mailFake
	syncer *ZohoMailSyncer
	cal    *CalendarSyncer
	sdb    string
}

func newMailEnv(t *testing.T) *mailEnv {
	t.Helper()
	env := newOAuthEnv(t)
	fake := &mailFake{inner: env.idp, override: map[string]fakeAnswer{}, methods: map[string]int{}}
	env.oc.Next = fake
	path := filepath.Join(t.TempDir(), "sync.db")
	sdb, err := db.OpenSync(path, filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	m := &mailEnv{oauthEnv: env, fake: fake, syncer: NewZohoMailSyncer(env.oc, repository.NewMailStore(sdb)),
		cal: NewCalendarSyncer(env.oc, repository.NewCalendarStore(sdb)), sdb: path}
	// The fan-out app.go builds: both hooks run, errors joined.
	env.oc.SetAccountHook(func(ctx context.Context, grant, ref, event string) error {
		return errors.Join(m.cal.OnAccount(ctx, grant, ref, event), m.syncer.OnAccount(ctx, grant, ref, event))
	})
	return m
}

// connect connects the company account and arms the fake for the sync's reads.
func (m *mailEnv) connect(t *testing.T) {
	t.Helper()
	if err := m.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-mail-1"); err != nil {
		t.Fatal(err)
	}
	m.fake.set(func(f *mailFake) { f.armed = true })
}

// connectOff connects and then turns the mail switch Off, the state in which a
// sync reads the count only (GYST-308 behaviour, kept under GYST-323).
func (m *mailEnv) connectOff(t *testing.T) {
	t.Helper()
	m.connect(t)
	if err := m.syncer.SetMailSwitch(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

func (m *mailEnv) ref(t *testing.T) string {
	t.Helper()
	a, err := m.repo.GetAccountByLabel(context.Background(), IntegrationZohoMail, LabelCompany)
	if err != nil || a == nil {
		t.Fatalf("no company account: %v", err)
	}
	return a.AccountRef
}

func (m *mailEnv) status(t *testing.T) (outcome, code string) {
	t.Helper()
	a, _ := m.repo.GetAccountByLabel(context.Background(), IntegrationZohoMail, LabelCompany)
	return a.LastTestOutcome, a.LastErrorCode
}

func (m *mailEnv) stored(t *testing.T) (repository.MailCount, bool) {
	t.Helper()
	c, ok, err := m.syncer.Store.Count(context.Background(), IntegrationZohoMail, m.ref(t))
	if err != nil {
		t.Fatal(err)
	}
	return c, ok
}

// expire makes the cached access credential too old to use.
func (m *mailEnv) expire() { m.now = m.now.Add(2 * time.Hour) }

func (m *mailEnv) tick() { m.now = m.now.Add(3 * time.Minute) }

func (m *mailEnv) refreshRows(t *testing.T) int {
	return m.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'integration.refresh'`)
}

func (m *mailEnv) setIdP(fn func(*fakeIdP)) {
	m.idp.mu.Lock()
	defer m.idp.mu.Unlock()
	fn(m.idp)
}

func TestZohoMailProfileGolden(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	p := ZohoMailProfile()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(p.Ops) != 3 {
		t.Fatalf("%d operations", len(p.Ops))
	}
	paths := map[string][]string{}
	for _, op := range p.Ops {
		if op.Method != http.MethodGet || op.Host != "mail.zohocloud.ca" {
			t.Errorf("operation %s %s%s", op.Method, op.Host, op.Path)
		}
		paths[op.Path] = op.Query
	}
	if _, ok := paths["/api/accounts"]; !ok || len(paths) != 3 {
		t.Fatalf("paths %v", paths)
	}
	if q := paths["/api/accounts/{accountId}/folders"]; len(q) != 0 {
		t.Errorf("folders query keys %v", q)
	}
	if got := strings.Join(paths["/api/accounts/{accountId}/messages/view"], ","); got != "folderId,start,limit,status" {
		t.Errorf("list query keys %q", got)
	}

	_, m := newGateEnv(t, GatedIntegrations...)
	hits := 0
	next := rtFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
	})
	tok := func(context.Context) (sealbox.Secret, error) {
		return sealbox.NewSecret([]byte("fictional-access-token-0000000001")), nil
	}
	c, err := NewScopedClient(m, p, tok, next)
	if err != nil {
		t.Fatal(err)
	}
	base := "https://mail.zohocloud.ca/api/accounts/" + mailAccount
	for _, u := range []string{"https://mail.zohocloud.ca/api/accounts", base + "/folders",
		base + "/messages/view?folderId=" + inboxID + "&start=1&limit=200&status=unread"} {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatalf("refused %s: %v", u, err)
		}
		resp.Body.Close()
	}
	if hits != 3 {
		t.Fatalf("%d hits", hits)
	}
	// The content read, a send, and anything else stay refused: no request reaches
	// the transport.
	for _, u := range []string{
		base + "/folders/" + inboxID + "/messages/1/content",
		base + "/messages/1/content",
		base + "/messages",
		base + "/messages/view/1",
		base + "/messages/view?folderId=1&x=1",
		"https://mail.zohocloud.com/api/accounts",
		"http://mail.zohocloud.ca/api/accounts",
	} {
		if r, err := c.Get(u); err == nil {
			r.Body.Close()
			t.Errorf("allowed GET %s", u)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, u := range []string{base + "/messages", base + "/messages/view", base + "/folders"} {
			req, _ := http.NewRequest(method, u, strings.NewReader("{}"))
			if r, err := c.Do(req); err == nil {
				r.Body.Close()
				t.Errorf("allowed %s %s", method, u)
			}
		}
	}
	if hits != 3 {
		t.Errorf("a refused request reached the transport (%d hits)", hits)
	}
	// The registry still asks the same four scopes: read needs no new consent.
	if got := strings.Join(scopesZohoMail, ","); got != "ZohoMail.messages.CREATE,ZohoMail.accounts.READ,ZohoMail.messages.READ,ZohoMail.folders.READ" {
		t.Errorf("zoho scopes changed: %s", got)
	}
}

func TestMailSyncCountsUnreadInTheInboxOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connectOff(t)
	m.fake.set(func(f *mailFake) { f.unread, f.sentRows = 7, 12 })
	m.expire()
	refreshes := m.idp.refreshCall
	if err := m.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	c, ok := m.stored(t)
	if !ok || c.Unread != 7 || c.More || !c.At.Equal(m.now) {
		t.Fatalf("stored %+v %v", c, ok)
	}
	if m.idp.refreshCall != refreshes+1 {
		t.Errorf("refresh calls %d", m.idp.refreshCall-refreshes)
	}
	// GET only, the credential in the Zoho header, the Sent folder never listed.
	if len(m.fake.methods) != 1 || m.fake.methods["GET"] != 3 {
		t.Errorf("methods %v", m.fake.methods)
	}
	for _, a := range m.fake.authz {
		if !strings.HasPrefix(a, "Zoho-oauthtoken acc-") {
			t.Errorf("authorization %q", a)
		}
	}
	if m.fake.sentListed != 0 {
		t.Error("the Sent folder was listed")
	}
	for _, s := range m.fake.listStatuses {
		if s != "unread" {
			t.Errorf("list status %q", s)
		}
	}
	// No content, no write path in any request.
	for _, l := range m.fake.log {
		if strings.Contains(l, "content") || !strings.HasPrefix(l, "GET ") {
			t.Errorf("request %s", l)
		}
	}
	// The brief's reader sees the count and the account is connected.
	if got, ok, err := m.syncer.Stored(ctx); err != nil || !ok || got.Unread != 7 {
		t.Errorf("Stored %+v %v %v", got, ok, err)
	}
	// A second tick makes one more account-free round: the account id is kept in
	// memory, so Zoho's accounts list is not asked again.
	calls := len(m.fake.log)
	m.tick()
	m.syncer.Sync(ctx)
	for _, l := range m.fake.log[calls:] {
		if strings.Contains(l, "/api/accounts?") {
			t.Errorf("the account id was read again: %s", l)
		}
	}
}

func TestMailSyncPagesUpToOneThousand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		unread    int
		want      int
		more      bool
		listCalls int
		pagedAt   string // the start values asked for
	}{
		{0, 0, false, 1, "1"},
		{199, 199, false, 1, "1"},
		{200, 200, false, 2, "1,201"}, // exactly one full page, then an empty one
		{450, 450, false, 3, "1,201,401"},
		{999, 999, false, 5, "1,201,401,601,801"},
		{1000, 1000, true, 5, "1,201,401,601,801"}, // a full fifth page cannot say there is no more
		{1200, 1000, true, 5, "1,201,401,601,801"},
	} {
		t.Run(strconv.Itoa(tc.unread), func(t *testing.T) {
			m := newMailEnv(t)
			m.connectOff(t)
			m.fake.set(func(f *mailFake) { f.unread = tc.unread })
			m.syncer.Sync(ctx)
			c, ok := m.stored(t)
			if !ok || c.Unread != tc.want || c.More != tc.more {
				t.Fatalf("stored %+v", c)
			}
			if m.fake.listsMade() != tc.listCalls {
				t.Errorf("%d list calls, want %d", m.fake.listsMade(), tc.listCalls)
			}
			var starts []string
			for _, l := range m.fake.log {
				if strings.Contains(l, "/messages/view") {
					v, _ := url.ParseQuery(strings.SplitN(l, "?", 2)[1])
					starts = append(starts, v.Get("start"))
				}
			}
			if strings.Join(starts, ",") != tc.pagedAt {
				t.Errorf("starts %v", starts)
			}
		})
	}
}

func TestMissingInboxOrSentFolderIsBadAnswerAndKeepsTheOldCount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		fn   func(*mailFake)
	}{{"no inbox", func(f *mailFake) { f.noInbox = true }}, {"no sent", func(f *mailFake) { f.noSent = true }}} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMailEnv(t)
			m.connect(t)
			m.fake.set(func(f *mailFake) { f.unread = 5 })
			m.syncer.Sync(ctx)
			before, _ := m.stored(t)
			m.tick()
			m.fake.set(func(f *mailFake) { f.unread = 9; tc.fn(f) })
			lists := m.fake.listsMade()
			m.syncer.Sync(ctx)
			if o, code := m.status(t); o != "unreachable" || code != "provider_unreachable" {
				t.Errorf("status %q %q", o, code)
			}
			if after, _ := m.stored(t); after != before {
				t.Errorf("count changed %+v -> %+v", before, after)
			}
			if m.fake.listsMade() != lists {
				t.Error("messages were listed from a half-known mailbox")
			}
			if !strings.Contains(m.logs.String(), `code=bad_answer`) {
				t.Errorf("logs: %s", m.logs.String())
			}
		})
	}
}

func TestMailSyncFailuresKeepTheCountAndDoNotLoop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	huge := `{"status":{"code":200},"data":"` + strings.Repeat("a", zoho.CountStreamLimit+1) + `"}`
	for _, tc := range []struct {
		name   string
		kind   string
		a      fakeAnswer
		code   string
		status string // the account's outcome afterwards
	}{
		{"429", "list", fakeAnswer{status: 429, body: `{}`}, "rate_limited", "unreachable"},
		{"other 4xx", "list", fakeAnswer{status: 418, body: `{}`}, "rate_limited", "unreachable"},
		{"500", "list", fakeAnswer{status: 500, body: `{}`}, "server", "unreachable"},
		{"503 on folders", "folders", fakeAnswer{status: 503, body: `{}`}, "server", "unreachable"},
		{"200 with status 500", "list", fakeAnswer{body: `{"status":{"code":500},"data":[]}`}, "server", "unreachable"},
		{"over the stream ceiling", "list", fakeAnswer{body: huge}, "bad_answer", "unreachable"},
		{"not json", "list", fakeAnswer{body: `<html>`}, "bad_answer", "unreachable"},
		{"timeout", "list", fakeAnswer{err: &url.Error{Op: "Get", URL: "https://mail.zohocloud.ca/api/accounts?x=" + plantedAddr, Err: errors.New("timeout")}}, "unreachable", "unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMailEnv(t)
			m.connect(t)
			m.fake.set(func(f *mailFake) { f.unread = 4 })
			m.syncer.Sync(ctx)
			before, _ := m.stored(t)
			m.tick()
			m.fake.force(tc.kind, tc.a)
			r0, calls, tokens := m.refreshRows(t), len(m.fake.log), m.idp.tokenCalls
			for i := 0; i < 3; i++ {
				m.syncer.Sync(ctx) // three ticks' worth of calls, never more than one try each
			}
			if o, code := m.status(t); o != tc.status || code != "provider_unreachable" {
				t.Errorf("status %q %q", o, code)
			}
			if after, _ := m.stored(t); after != before {
				t.Errorf("count or synced-at changed: %+v -> %+v", before, after)
			}
			if m.refreshRows(t) != r0+1 {
				t.Errorf("%d integration.refresh rows for three failed syncs", m.refreshRows(t)-r0)
			}
			// No retry loop: each sync made at most the accounts/folders/list reads
			// of one pass (3 syncs, 3 reads each at most), and no token storm.
			if made := len(m.fake.log) - calls; made > 9 || m.idp.tokenCalls != tokens {
				t.Errorf("%d zoho calls, %d token calls", made, m.idp.tokenCalls-tokens)
			}
			if !strings.Contains(m.logs.String(), "code="+tc.code) {
				t.Errorf("no log line with code %s: %s", tc.code, m.logs.String())
			}
			// The next good answer clears it with one more audit row.
			m.fake.force(tc.kind, fakeAnswer{})
			m.tick()
			m.syncer.Sync(ctx)
			if o, code := m.status(t); o != "ok" || code != "" {
				t.Errorf("after a good sync %q %q", o, code)
			}
			if c, _ := m.stored(t); !c.At.Equal(m.now) {
				t.Error("synced-at did not move on the good sync")
			}
		})
	}
}

// A 401 drops the cached short-lived credential (and the cached account id), so
// the next tick renews it with a token call. It writes no status of its own.
func TestMailSync401DropsTheCachedAccessCredential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.syncer.Sync(ctx)
	calls := m.idp.refreshCall
	m.fake.force("list", fakeAnswer{status: 401, body: `{"status":{"code":401}}`})
	m.syncer.Sync(ctx)
	if o, _ := m.status(t); o != "ok" {
		t.Errorf("a 401 set status %q", o)
	}
	m.fake.force("list", fakeAnswer{})
	m.syncer.Sync(ctx)
	if m.idp.refreshCall <= calls {
		t.Error("the next sync reused the refused access credential")
	}
	if o, _ := m.status(t); o != "ok" {
		t.Errorf("status %q", o)
	}
}

// The requirement: a refused permission is Connect again, never an empty mailbox.
func TestRefusedPermissionIsScopeMissingAndNeverAnEmptyMailbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scope401 := fakeAnswer{status: 401, body: `{"status":{"code":401,"description":"Invalid OAuth scope"},"data":{"errorCode":"INVALID_OAUTHSCOPE","moreInfo":"` + plantedAddr + `"}}`}
	for _, tc := range []struct {
		name string
		kind string
		a    fakeAnswer
	}{
		{"403 on the list", "list", fakeAnswer{status: 403, body: `{"status":{"code":403},"data":{"moreInfo":"` + plantedAddr + `"}}`}},
		{"401 INVALID_OAUTHSCOPE on the list", "list", scope401},
		{"403 on folders", "folders", fakeAnswer{status: 403, body: `{}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMailEnv(t)
			// Zoho's connect answer did not list the permissions: scope_unreported.
			m.setIdP(func(i *fakeIdP) { i.omitScope = true })
			m.connect(t)
			m.setIdP(func(i *fakeIdP) { i.omitScope = false })
			if _, code := m.status(t); code != ErrCodeScopeUnreported {
				t.Fatalf("setup: code %q", code)
			}
			m.fake.set(func(f *mailFake) { f.unread = 3 })
			m.syncer.Sync(ctx) // a good first count exists
			m.tick()
			m.fake.force(tc.kind, tc.a)
			r0 := m.refreshRows(t)
			m.syncer.Sync(ctx)
			o, code := m.status(t)
			if o != "scope_missing" || code != "scope_missing" {
				t.Fatalf("status %q %q", o, code)
			}
			if m.refreshRows(t) != r0+1 {
				t.Errorf("%d audit rows", m.refreshRows(t)-r0)
			}
			// The card state and the Secretary's word both say Connect again.
			states := m.oc.AccountStates(ctx, IntegrationZohoMail)
			if len(states) != 1 || states[0].State != "reconnect" || !states[0].ScopeMissing {
				t.Errorf("account states %+v", states)
			}
			// Nothing is shown: the syncer is not connected and the reader refuses.
			if m.syncer.Connected(ctx) {
				t.Error("Connected while a permission is missing")
			}
			if _, _, err := m.syncer.Stored(ctx); !errors.Is(err, ErrMailNotConnected) {
				t.Errorf("Stored: %v", err)
			}
			// Sync did not turn the status into unreachable on a repeat.
			m.tick()
			m.syncer.Sync(ctx)
			if o, _ := m.status(t); o != "scope_missing" {
				t.Errorf("after a repeat %q", o)
			}
			if m.refreshRows(t) != r0+1 {
				t.Errorf("a repeat wrote audit rows: %d", m.refreshRows(t)-r0)
			}
			if strings.Contains(m.logs.String(), plantedAddr) {
				t.Error("provider text reached a log")
			}
		})
	}
}

// A good sync clears scope_missing only when the folder list and the message list
// both answered 200.
func TestGoodSyncClearsScopeMissingOnlyWhenFoldersAndMessagesBothAnswer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.fake.force("list", fakeAnswer{status: 403, body: `{}`})
	m.syncer.Sync(ctx)
	if o, _ := m.status(t); o != "scope_missing" {
		t.Fatalf("setup %q", o)
	}
	for _, tc := range []struct {
		name, kind string
		a          fakeAnswer
	}{
		{"folders ok, list 403", "list", fakeAnswer{status: 403, body: `{}`}},
		{"folders 403, list ok", "folders", fakeAnswer{status: 403, body: `{}`}},
		{"folders ok, list 500", "list", fakeAnswer{status: 500, body: `{}`}},
		{"folders 500, list ok", "folders", fakeAnswer{status: 500, body: `{}`}},
	} {
		m.fake.force("list", fakeAnswer{})
		m.fake.force("folders", fakeAnswer{})
		m.fake.force(tc.kind, tc.a)
		m.tick()
		m.syncer.Sync(ctx)
		if o, _ := m.status(t); o != "scope_missing" {
			t.Errorf("%s: status %q", tc.name, o)
		}
	}
	m.fake.force("list", fakeAnswer{})
	m.fake.force("folders", fakeAnswer{})
	m.tick()
	m.syncer.Sync(ctx)
	if o, code := m.status(t); o != "ok" || code != "" {
		t.Errorf("after both answered: %q %q", o, code)
	}
	if st := m.oc.AccountStates(ctx, IntegrationZohoMail); st[0].State != "connected" || st[0].ScopeMissing {
		t.Errorf("states %+v", st)
	}
}

// Zoho's refresh answer has no scope field: it never sets scope_missing and never
// clears one (GYST-270 rule), for the zoho_mail grant too.
func TestZohoRefreshWithoutScopeNeverSetsOrClearsScopeMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	ref := m.ref(t)
	m.expire()
	m.setIdP(func(i *fakeIdP) { i.omitRefreshScope = true })
	if _, err := m.oc.accessFor(ctx, IntegrationZohoMail, ref); err != nil {
		t.Fatal(err)
	}
	if o, _ := m.status(t); o != "ok" {
		t.Errorf("an answer with no scope field set %q", o)
	}
	// A read set scope_missing; a refresh with no scope field leaves it.
	m.fake.force("list", fakeAnswer{status: 403, body: `{}`})
	m.syncer.Sync(ctx)
	m.fake.force("list", fakeAnswer{})
	m.expire()
	if _, err := m.oc.accessFor(ctx, IntegrationZohoMail, ref); err != nil {
		t.Fatal(err)
	}
	if o, _ := m.status(t); o != "scope_missing" {
		t.Errorf("a refresh with no scope field cleared scope_missing: %q", o)
	}
	// A refresh that lists a scope short of the registry sets it too.
	m.setIdP(func(i *fakeIdP) { i.omitRefreshScope = false; i.scope = scopesZohoMail[0] })
	m.expire()
	if _, err := m.oc.accessFor(ctx, IntegrationZohoMail, ref); !errors.Is(err, ErrConnectAgain) {
		t.Errorf("short scope list: %v", err)
	}
}

// Zoho throttles token requests (10 in 10 minutes) with the one non-RFC error
// "Access Denied". Only that exact answer on a zoho_mail refresh is unreachable.
func TestOnlyZohosExactThrottleAnswerIsUnreachable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, shape := range []struct {
		name   string
		status int
	}{{"4xx answer", 400}, {"200 answer with an error", 200}} {
		t.Run("throttle "+shape.name, func(t *testing.T) {
			m := newMailEnv(t)
			m.connect(t)
			m.syncer.Sync(ctx)
			ref := m.ref(t)
			m.expire()
			m.setIdP(func(i *fakeIdP) {
				i.tokenStatus, i.tokenErr, i.echo = shape.status, "Access Denied", "You have made too many requests continuously. Please try again after some time."
			})
			if _, err := m.oc.accessFor(ctx, IntegrationZohoMail, ref); !errors.Is(err, ErrProviderUnreachable) {
				t.Fatalf("throttle gave %v", err)
			}
			if o, code := m.status(t); o != "unreachable" || code != "provider_unreachable" {
				t.Errorf("status %q %q", o, code)
			}
			if st := m.oc.AccountStates(ctx, IntegrationZohoMail); st[0].State != "unreachable" {
				t.Errorf("card state %q", st[0].State)
			}
			// The next tick retries (nothing holds it back) and recovers by itself.
			tokens := m.idp.tokenCalls
			m.tick()
			m.syncer.Sync(ctx)
			if m.idp.tokenCalls != tokens+1 {
				t.Errorf("the next tick made %d token calls", m.idp.tokenCalls-tokens)
			}
			m.setIdP(func(i *fakeIdP) { i.tokenStatus, i.tokenErr = 0, "" })
			m.expire()
			m.tick()
			m.fake.set(func(f *mailFake) { f.unread = 2 })
			m.syncer.Sync(ctx)
			if c, ok := m.stored(t); !ok || c.Unread != 2 {
				t.Errorf("no recovery: %+v", c)
			}
			if o, _ := m.status(t); o != "ok" {
				t.Errorf("status after recovery %q", o)
			}
		})
	}
	for _, tc := range []struct {
		name, grant, label, code string
		status                   int
	}{
		{"zoho invalid_grant", IntegrationZohoMail, LabelCompany, "invalid_grant", 400},
		{"zoho unknown non-RFC error", IntegrationZohoMail, LabelCompany, "Something Else", 400},
		{"zoho unknown non-RFC error in a 200", IntegrationZohoMail, LabelCompany, "Something Else", 200},
		{"zoho RFC access_denied", IntegrationZohoMail, LabelCompany, "access_denied", 400},
		{"zoho RFC access_denied in a 200", IntegrationZohoMail, LabelCompany, "access_denied", 200},
		{"zoho near miss", IntegrationZohoMail, LabelCompany, "access denied", 400},
		{"zoho near miss with a space", IntegrationZohoMail, LabelCompany, "Access Denied ", 400},
		{"google Access Denied", IntegrationGoogleMail, LabelMain, "Access Denied", 400},
		{"google Access Denied in a 200", IntegrationGoogleMail, LabelMain, "Access Denied", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMailEnv(t)
			if err := m.connectAs(t, tc.grant, tc.label, "acct-x"); err != nil {
				t.Fatal(err)
			}
			a, _ := m.repo.GetAccountByLabel(ctx, tc.grant, tc.label)
			m.expire()
			m.setIdP(func(i *fakeIdP) { i.tokenStatus, i.tokenErr = tc.status, tc.code })
			if _, err := m.oc.accessFor(ctx, tc.grant, a.AccountRef); !errors.Is(err, ErrConnectAgain) {
				t.Fatalf("gave %v, want Connect again", err)
			}
			if a2, _ := m.repo.GetAccountByLabel(ctx, tc.grant, tc.label); a2.LastTestOutcome != "reconnect" {
				t.Errorf("status %q", a2.LastTestOutcome)
			}
			if st := m.oc.AccountStates(ctx, tc.grant); st[0].State != "reconnect" {
				t.Errorf("card state %q", st[0].State)
			}
			// Reconnect is final: no retry loop until the owner connects again.
			tokens := m.idp.tokenCalls
			for i := 0; i < 3; i++ {
				m.oc.accessFor(ctx, tc.grant, a.AccountRef)
			}
			if m.idp.tokenCalls != tokens {
				t.Errorf("%d more token calls after reconnect", m.idp.tokenCalls-tokens)
			}
		})
	}
}

// A Google account whose last read found a missing permission also says Connect
// again; the reconnect and unreachable card states are as before.
func TestAccountStatesScopeMissingReconnectAndUnreachable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	if err := m.connectAs(t, IntegrationGoogleCalendar, LabelMain, addrA); err != nil {
		t.Fatal(err)
	}
	a, _ := m.repo.GetAccountByLabel(ctx, IntegrationGoogleCalendar, LabelMain)
	for _, tc := range []struct {
		outcome, code, state string
		scope                bool
	}{
		{"ok", "", "connected", false},
		{"scope_missing", "scope_missing", "reconnect", true},
		{"reconnect", "invalid_grant", "reconnect", false},
		{"unreachable", "provider_unreachable", "unreachable", false},
	} {
		if err := m.repo.SetAccountStatus(ctx, IntegrationGoogleCalendar, a.AccountRef, tc.outcome, tc.code, clock.FormatInstant(m.now)); err != nil {
			t.Fatal(err)
		}
		st := m.oc.AccountStates(ctx, IntegrationGoogleCalendar)
		if len(st) != 1 || st[0].State != tc.state || st[0].ScopeMissing != tc.scope {
			t.Errorf("%s: %+v", tc.outcome, st)
		}
	}
}

func TestMailPurgeOnDisconnectReconnectAndRevoke(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.fake.set(func(f *mailFake) { f.unread = 6 })
	m.syncer.Sync(ctx)
	ref := m.ref(t)
	// A calendar row and another ref's mail row must survive a mail purge.
	now := m.now
	if err := m.cal.Store.ReplaceWindow(ctx, IntegrationGoogleCalendar, "cal-ref", []repository.CalendarRow{{ID: "e", Start: now, End: now.Add(time.Hour), Busy: true, Title: "Fictional lunch"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := m.syncer.Store.ReplaceCount(ctx, IntegrationZohoMail, "some-other-ref", 1, false, now); err != nil {
		t.Fatal(err)
	}
	calRows := func() int {
		rows, _, _ := m.cal.Store.Day(ctx, IntegrationGoogleCalendar, "cal-ref", now.AddDate(0, 0, -1), now.AddDate(0, 0, 1))
		return len(rows)
	}

	// Disconnect.
	if err := m.oc.Disconnect(ctx, IntegrationZohoMail, LabelCompany, actorFor()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, ref); ok {
		t.Error("the count survived a Disconnect")
	}
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, "some-other-ref"); !ok {
		t.Error("another ref lost its count")
	}
	if calRows() != 1 {
		t.Error("a mail Disconnect removed calendar rows")
	}
	if _, _, err := m.syncer.Stored(ctx); !errors.Is(err, ErrMailNotConnected) {
		t.Errorf("Stored after Disconnect: %v", err)
	}

	// Connect again, sync, then reconnect (same label): the old count goes. The
	// connect's extra job is keyed by the clock, so the pinned clock moves on.
	m.tick()
	m.connect(t)
	m.syncer.Sync(ctx)
	ref2 := m.ref(t)
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, ref2); !ok {
		t.Fatal("no count after a new connect and sync")
	}
	m.tick()
	if err := m.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-mail-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, ref2); ok {
		t.Error("the count survived a reconnect")
	}
	if calRows() != 1 {
		t.Error("a mail reconnect removed calendar rows")
	}

	// A connect queues one extra sync job.
	if n := m.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'zoho_mail.sync'`); n < 2 {
		t.Errorf("%d zoho_mail.sync jobs queued by connects", n)
	}

	// Revoke of zoho_mail: the sweep removes its rows; revoke of google_calendar
	// leaves the mail rows alone.
	m.syncer.Sync(ctx)
	if _, err := m.gate.Revoke(ctx, IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	if err := m.syncer.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, m.ref(t)); !ok {
		t.Error("revoking google_calendar removed mail rows")
	}
	if err := m.syncer.PurgeIntegration(ctx, IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, m.ref(t)); !ok {
		t.Error("purging google_calendar removed mail rows")
	}
	if _, err := m.gate.Revoke(ctx, IntegrationZohoMail); err != nil {
		t.Fatal(err)
	}
	if err := m.syncer.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, _ := m.syncer.Store.Keys(ctx); len(keys) != 0 {
		t.Errorf("rows of a revoked grant: %v", keys)
	}
	if m.syncer.Connected(ctx) {
		t.Error("Connected after a revoke")
	}
}

func TestMailSweepPurgesOrphanRefs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.syncer.Sync(ctx)
	if err := m.syncer.Store.ReplaceCount(ctx, IntegrationZohoMail, "orphan-ref", 3, false, m.now); err != nil {
		t.Fatal(err)
	}
	if err := m.syncer.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	keys, _ := m.syncer.Store.Keys(ctx)
	if len(keys) != 1 || keys[0].AccountRef != m.ref(t) {
		t.Errorf("keys after the sweep: %v", keys)
	}
}

// A sync in flight when Disconnect purges writes nothing for that ref afterwards.
func TestMailSyncInFlightWhenDisconnectedWritesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	ref := m.ref(t)
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	m.oc.Next = rtFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == zohoHost && strings.HasSuffix(r.URL.Path, "/folders") {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
		return m.fake.RoundTrip(r)
	})
	done := make(chan struct{})
	go func() { m.syncer.Sync(ctx); close(done) }()
	<-entered
	disc := make(chan error, 1)
	go func() { disc <- m.oc.Disconnect(ctx, IntegrationZohoMail, LabelCompany, actorFor()) }()
	time.Sleep(50 * time.Millisecond) // the purge is waiting for the sync lock
	close(gate)
	<-done
	if err := <-disc; err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := m.syncer.Store.Count(ctx, IntegrationZohoMail, ref); ok {
		t.Error("a count was written after a disconnect during a sync")
	}
}

func TestMailSyncDoesNothingWhenNotConnectedOrOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.fake.set(func(f *mailFake) { f.armed = true })
	m.syncer.Sync(ctx)
	if len(m.fake.log) != 0 || m.syncer.Connected(ctx) {
		t.Error("a sync ran with no account")
	}
	m.connect(t)
	if !m.syncer.Connected(ctx) {
		t.Fatal("not connected after connect")
	}
	m.gate.Revoke(ctx, IntegrationZohoMail)
	made := len(m.fake.log) // the connect's own probe is already in the log
	m.syncer.Sync(ctx)
	if len(m.fake.log) != made {
		t.Error("a sync ran with the grant off")
	}
	if m.syncer.Connected(ctx) {
		t.Error("Connected with the grant off")
	}
}

func TestEnqueueMailSyncDedupesPerThreeMinutes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	now := time.Date(2026, 12, 22, 10, 3, 0, 0, time.UTC) // minute 3 starts a slot
	for _, add := range []time.Duration{0, 30 * time.Second, 2 * time.Minute} {
		if err := EnqueueMailSync(ctx, m.repo, now.Add(add)); err != nil {
			t.Fatal(err)
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'zoho_mail.sync'`); n != 1 {
		t.Errorf("%d jobs in one slot", n)
	}
	if err := EnqueueMailSync(ctx, m.repo, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'zoho_mail.sync'`); n != 2 {
		t.Errorf("%d jobs over two slots", n)
	}
}

// Logs and audit carry fixed codes and counts only: no subject, name, address or
// id of the mailbox reaches a log line, an audit row, a database file or an error.
func TestMailSyncLeaksNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		kind string
		a    fakeAnswer
	}{
		{"success", "", fakeAnswer{}},
		{"401", "list", fakeAnswer{status: 401, body: `{"data":{"moreInfo":"` + plantedAddr + `"}}`}},
		{"403", "list", fakeAnswer{status: 403, body: `{"data":{"moreInfo":"` + plantedAddr + `"}}`}},
		{"500", "list", fakeAnswer{status: 500, body: plantedAddr}},
		{"timeout", "list", fakeAnswer{err: &url.Error{Op: "Get", URL: "https://mail.zohocloud.ca/api/accounts/" + mailAccount + "?x=" + plantedAddr, Err: errors.New("timeout")}}},
		{"oversize", "list", fakeAnswer{body: `{"status":{"code":200},"data":"` + strings.Repeat("a", 2<<20) + `"}`}},
		{"bad json", "list", fakeAnswer{body: `{"data":[` + plantedAddr}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMailEnv(t)
			m.connectOff(t)
			m.fake.set(func(f *mailFake) { f.unread = 3; f.sentRows = 2 })
			if tc.kind != "" {
				m.fake.force(tc.kind, tc.a)
			}
			m.syncer.Sync(ctx)
			var sink bytes.Buffer
			sink.Write(m.logs.Bytes())
			sink.Write(dumpAll(t, m.oauthEnv))
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if b, err := os.ReadFile(m.sdb + suffix); err == nil {
					sink.Write(b)
				}
			}
			for _, bad := range []string{plantedAddr, "pat.planted", plantedSubj, plantedName, mailAccount, inboxID, sentID, "snippet", "acc-", "messages/view", "zohocloud"} {
				if strings.Contains(sink.String(), bad) {
					t.Errorf("%q reached a sink", bad)
				}
			}
			if tc.name == "success" {
				if c, ok := m.stored(t); !ok || c.Unread != 3 {
					t.Fatalf("stored %+v", c)
				}
				if !strings.Contains(m.logs.String(), "zoho_mail.sync") || !strings.Contains(m.logs.String(), "unread=3") {
					t.Errorf("no count log line: %s", m.logs.String())
				}
			}
		})
	}
}

// The sync.db schema of this ticket holds a count and times, no text column.
func TestMailTableHoldsNoMailText(t *testing.T) {
	t.Parallel()
	m := newMailEnv(t)
	sdb, err := db.OpenSync(m.sdb, filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	rows, err := sdb.Query(`SELECT name FROM pragma_table_info('mail_sync') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		cols = append(cols, n)
	}
	if got := strings.Join(cols, ","); got != "integration,account_ref,synced_at,unread_count,unread_more" {
		t.Errorf("mail_sync columns %s", got)
	}
	var tables int
	sdb.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'mail%'`).Scan(&tables)
	// GYST-323: mail_sync (count), mail_headers (four fields) and mail_ai_switch.
	if tables != 3 {
		t.Errorf("%d mail tables", tables)
	}
}

// GYST-323 security review: if the sync that On queues cannot be queued, the
// switch still ends On and SetMailSwitch returns no error, so the handler writes
// a success audit row and no 500 page, and the tick is the retry.
func TestMailSwitchOnSurvivesAFailedSyncQueue(t *testing.T) {
	t.Parallel()
	m := newMailEnv(t)
	m.connectOff(t)
	if _, err := m.db.Exec(`DROP TABLE jobs`); err != nil {
		t.Fatal(err)
	}
	if err := m.syncer.SetMailSwitch(context.Background(), true); err != nil {
		t.Fatalf("On returned %v", err)
	}
	if !m.syncer.MailSwitch(context.Background()) {
		t.Fatal("the switch is not On")
	}
}

// GYST-321: a valid unread page over 1 MiB (long made-up recipient lists) is
// counted; the card does not turn Unreachable.
func TestMailSyncCountsAnUnreadPageOverOneMiB(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connectOff(t)
	var rows []string
	for i := 0; i < zoho.PageSize; i++ {
		rows = append(rows, fmt.Sprintf(`{"messageId":"%d","toAddress":%q,"summary":"fictional"}`, i+1, strings.Repeat("fictional@example.invalid,", 250)))
	}
	body := `{"status":{"code":200},"data":[` + strings.Join(rows, ",") + `]}`
	if len(body) <= zoho.BodyLimit {
		t.Fatalf("fixture is %d bytes, not over 1 MiB", len(body))
	}
	m.fake.force("list", fakeAnswer{body: body})
	m.syncer.Sync(ctx)
	if o, code := m.status(t); o == "unreachable" || code == "provider_unreachable" {
		t.Errorf("status %q %q", o, code)
	}
	c, ok := m.stored(t)
	if !ok || c.Unread != MailCountCap || !c.More {
		t.Errorf("stored %+v %v", c, ok)
	}
}

// GYST-321: Stored and StoredHeaders race a Disconnect and a reconnect. Each call
// returns a result or ErrMailNotConnected; none may panic.
func TestMailStoredAndStoredHeadersSurviveDisconnect(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	ctx := context.Background()
	m := newMailEnv(t)
	m.connect(t)
	m.fake.set(func(f *mailFake) { f.unread = 4 })
	m.syncer.Sync(ctx)
	var panics, calls atomic.Int64
	call := func(f func()) {
		defer func() {
			if recover() != nil {
				panics.Add(1)
			}
		}()
		calls.Add(1)
		f()
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(headers bool) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				call(func() {
					var err error
					if headers {
						_, _, _, err = m.syncer.StoredHeaders(ctx, 10, false)
					} else {
						_, _, err = m.syncer.Stored(ctx)
					}
					if err != nil && !errors.Is(err, ErrMailNotConnected) {
						t.Errorf("unexpected error: %v", err)
					}
				})
			}
		}(i%2 == 0)
	}
	// Each cycle waits until the readers have made more calls, so every
	// disconnect window has readers in flight and a pass is not luck.
	const cycles = 40
	for i := 0; i < cycles; i++ {
		before := calls.Load()
		if err := m.oc.Disconnect(ctx, IntegrationZohoMail, LabelCompany, actorFor()); err != nil {
			t.Fatal(err)
		}
		if err := m.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-mail-1"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for calls.Load() < before+8 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Microsecond)
		}
	}
	close(stop)
	wg.Wait()
	if n := panics.Load(); n != 0 {
		t.Errorf("%d panics in %d calls", n, calls.Load())
	}
}

// GYST-321: Stored and StoredHeaders look up the company account once and pass
// the ref on. A second lookup after the Connected check is the nil dereference
// a Disconnect in between turns into a panic. Read from the source so the check
// has no timing in it.
func TestStoredReadersLookUpTheAccountOnce(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	fset := gotoken.NewFileSet()
	f, err := parser.ParseFile(fset, "mail_sync.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Body == nil || (fn.Name.Name != "Stored" && fn.Name.Name != "StoredHeaders") {
			continue
		}
		seen[fn.Name.Name] = true
		calls := map[string]int{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "s" {
						calls[sel.Sel.Name]++
					}
				}
			}
			return true
		})
		if calls["connectedAccount"] != 1 {
			t.Errorf("%s calls connectedAccount %d times, want 1", fn.Name.Name, calls["connectedAccount"])
		}
		if calls["account"] != 0 || calls["Connected"] != 0 {
			t.Errorf("%s calls account %d and Connected %d times, want 0 and 0", fn.Name.Name, calls["account"], calls["Connected"])
		}
	}
	if !seen["Stored"] || !seen["StoredHeaders"] {
		t.Fatalf("readers not found: %v", seen)
	}
}
