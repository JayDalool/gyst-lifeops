package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/providers/google"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// GYST-270 tests. A fictional Google answers the events read behind the
// connector's Next transport; every title, address and id is made up.

const (
	eventsPath  = "/calendar/v3/calendars/primary/events"
	plantedAddr = "pat.planted@leakscan-only.test"
)

// calendarFake answers the events read itself and hands every other request
// (token calls, the identity read) to the shared fake provider.
type calendarFake struct {
	inner http.RoundTripper
	mu    sync.Mutex

	calls   int
	status  int    // 0 = 200
	body    string // "" = a default page
	err     error  // a transport error
	reason  string
	headers []http.Header
	// gate, when set, makes the events call wait until it is closed.
	gate    chan struct{}
	entered chan struct{}
}

func (f *calendarFake) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.URL.Host != "www.googleapis.com" || req.URL.Path != eventsPath {
		return f.inner.RoundTrip(req)
	}
	f.mu.Lock()
	f.calls++
	f.headers = append(f.headers, req.Header.Clone())
	status, body, ferr, gate, entered := f.status, f.body, f.err, f.gate, f.entered
	f.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}
	if ferr != nil {
		return nil, ferr
	}
	if status == 0 {
		status = 200
	}
	if body == "" {
		body = defaultPage("Fictional standup", "2026-12-01T16:00:00-06:00", "2026-12-01T16:30:00-06:00")
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}, Request: req}, nil
}

func (f *calendarFake) set(status int, body string, err error) {
	f.mu.Lock()
	f.status, f.body, f.err = status, body, err
	f.mu.Unlock()
}

func defaultPage(title, start, end string) string {
	return fmt.Sprintf(`{"items":[{"id":"ev-1","status":"confirmed","summary":%q,"start":{"dateTime":%q},"end":{"dateTime":%q},`+
		`"description":"call %s","organizer":{"email":%q},"creator":{"email":%q},"attendees":[{"email":%q}],"location":"Room 9"}]}`,
		title, start, end, plantedAddr, plantedAddr, plantedAddr, plantedAddr)
}

type calEnv struct {
	*oauthEnv
	fake   *calendarFake
	syncer *CalendarSyncer
	sdb    string // sync.db path
}

func newCalEnv(t *testing.T) *calEnv {
	t.Helper()
	env := newOAuthEnv(t)
	fake := &calendarFake{inner: env.idp}
	env.oc.Next = fake
	path := filepath.Join(t.TempDir(), "sync.db")
	sdb, err := db.OpenSync(path, filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	c := &calEnv{oauthEnv: env, fake: fake, syncer: NewCalendarSyncer(env.oc, repository.NewCalendarStore(sdb)), sdb: path}
	env.oc.SetAccountHook(c.syncer.OnAccount)
	return c
}

func (c *calEnv) connectMain(t *testing.T, identity string) {
	t.Helper()
	if err := c.connectAs(t, IntegrationGoogleCalendar, LabelMain, identity); err != nil {
		t.Fatal(err)
	}
}

func (c *calEnv) mainRef(t *testing.T) string {
	t.Helper()
	a, err := c.repo.GetAccountByLabel(context.Background(), IntegrationGoogleCalendar, LabelMain)
	if err != nil || a == nil {
		t.Fatalf("no main account: %v", err)
	}
	return a.AccountRef
}

func (c *calEnv) status(t *testing.T) (outcome, code string) {
	t.Helper()
	a, _ := c.repo.GetAccountByLabel(context.Background(), IntegrationGoogleCalendar, LabelMain)
	return a.LastTestOutcome, a.LastErrorCode
}

func (c *calEnv) stored(t *testing.T) ([]repository.CalendarRow, time.Time) {
	t.Helper()
	rows, at, err := c.syncer.Store.Day(context.Background(), IntegrationGoogleCalendar, c.mainRef(t), c.now.AddDate(0, 0, -30), c.now.AddDate(0, 0, 200))
	if err != nil {
		t.Fatal(err)
	}
	return rows, at
}

func (c *calEnv) refreshRows(t *testing.T) int {
	return c.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'integration.refresh'`)
}

// expire makes the cached access credential too old to use.
func (c *calEnv) expire() { c.now = c.now.Add(2 * time.Hour) }

func TestCalendarProfileAllowsOnlyThePrimaryEventsRead(t *testing.T) {
	// GYST-329: own DB, dirs and fake servers per test, no package globals or wall-clock bounds; parallel to keep the -race run inside CI's budget.
	t.Parallel()
	_, m := newGateEnv(t, GatedIntegrations...)
	hits := 0
	next := rtFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		if r.URL.Query().Get("x") == "redirect" {
			return &http.Response{StatusCode: 302, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{"Location": {"https://evil.example/steal"}}, Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}, nil
	})
	tok := func(context.Context) (sealbox.Secret, error) {
		return sealbox.NewSecret([]byte("fictional-access-token-0000000001")), nil
	}
	c, err := NewScopedClient(m, GoogleCalendarProfile(), tok, next)
	if err != nil {
		t.Fatal(err)
	}
	base := "https://www.googleapis.com" + eventsPath
	allowed := base + "?timeMin=2026-12-01T00%3A00%3A00Z&timeMax=2027-04-01T00%3A00%3A00Z&singleEvents=true&orderBy=startTime&maxResults=250&pageToken=abc&fields=items(id)"
	resp, err := c.Get(allowed)
	if err != nil || hits != 1 {
		t.Fatalf("the events read was refused: %v (%d)", err, hits)
	}
	resp.Body.Close()
	for _, u := range []string{
		"https://www.googleapis.com/calendar/v3/calendars/other/events",
		"https://www.googleapis.com/calendar/v3/calendars/pat.planted%40leakscan-only.test/events",
		"https://www.googleapis.com/calendar/v3/users/me/calendarList",
		"https://www.googleapis.com/calendar/v3/calendars/primary/events/quickAdd",
		"https://www.googleapis.com/calendar/v3/calendars/primary/events/ev-1",
		base + "?x=1",
		base + "?singleEvents=true&singleEvents=false",
		"https://www.google.com" + eventsPath,
		"http://www.googleapis.com" + eventsPath,
	} {
		if r, err := c.Get(u); err == nil {
			r.Body.Close()
			t.Errorf("allowed %s", u)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		req, _ := http.NewRequest(method, base, strings.NewReader("{}"))
		if r, err := c.Do(req); err == nil {
			r.Body.Close()
			t.Errorf("allowed %s", method)
		}
	}
	if hits != 1 {
		t.Errorf("a refused request reached the transport (%d hits)", hits)
	}
	// A redirect from the allowed operation is not followed.
	r, err := c.Get(base + "?fields=items(id)&maxResults=1&timeMin=2026-12-01T00%3A00%3A00Z&x=redirect")
	if err == nil {
		r.Body.Close()
		t.Error("an extra query key was allowed")
	}
	redirecting := rtFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		return &http.Response{StatusCode: 302, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{"Location": {"https://evil.example/steal"}}, Request: r}, nil
	})
	rc, _ := NewScopedClient(m, GoogleCalendarProfile(), tok, redirecting)
	before := hits
	resp, err = rc.Get(allowed)
	if err != nil || resp.StatusCode != 302 || hits != before+1 {
		t.Errorf("redirect: %v %v hits %d", resp, err, hits-before)
	}
	// Only the events read was added: the profile still has no write.
	for _, op := range GoogleCalendarProfile().Ops {
		if op.Method != http.MethodGet {
			t.Errorf("profile holds %s %s", op.Method, op.Path)
		}
	}
}

func TestCalendarSyncUsesTheConnectorsCredentialSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.expire() // the connect left no cached access credential, and this one is old anyway
	calls := c.idp.refreshCall
	if err := c.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if c.idp.refreshCall != calls+1 || c.fake.calls != 1 {
		t.Fatalf("refresh calls %d, events calls %d", c.idp.refreshCall-calls, c.fake.calls)
	}
	h := c.fake.headers[0]
	if len(h) != 1 || !strings.HasPrefix(h.Get("Authorization"), "Bearer acc-") {
		t.Errorf("headers on the events call: %v", h)
	}
	rows, at := c.stored(t)
	if len(rows) != 1 || rows[0].Title != "Fictional standup" || !at.Equal(c.now) {
		t.Fatalf("stored %v at %v", rows, at)
	}
	// invalid_grant: rows and synced-at stay, the account shows reconnect, one
	// integration.refresh row, one token call, no retry loop.
	c.idp.mu.Lock()
	c.idp.tokenStatus, c.idp.tokenErr, c.idp.refreshOf = 400, "invalid_grant", map[string]string{}
	c.idp.mu.Unlock()
	c.expire()
	r0, tokens, ev := c.refreshRows(t), c.idp.tokenCalls, c.fake.calls
	for i := 0; i < 3; i++ {
		c.syncer.Sync(ctx)
	}
	if o, _ := c.status(t); o != "reconnect" {
		t.Errorf("status %q", o)
	}
	if c.refreshRows(t) != r0+1 || c.idp.tokenCalls != tokens+1 || c.fake.calls != ev {
		t.Errorf("refresh rows +%d, token calls +%d, events calls +%d", c.refreshRows(t)-r0, c.idp.tokenCalls-tokens, c.fake.calls-ev)
	}
	if rows2, at2 := c.stored(t); len(rows2) != 1 || !at2.Equal(at) {
		t.Errorf("rows or synced-at changed: %v %v", rows2, at2)
	}
}

func TestCalendarSyncFiveHundredSetsUnreachableOnThatAccountOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	if err := c.connectAs(t, IntegrationGoogleMail, LabelMain, addrB); err != nil {
		t.Fatal(err)
	}
	c.expire()
	c.idp.mu.Lock()
	c.idp.tokenStatus = 503
	c.idp.mu.Unlock()
	c.syncer.Sync(ctx)
	o, code := c.status(t)
	if o != "unreachable" || code != "provider_unreachable" {
		t.Errorf("calendar %q %q", o, code)
	}
	mail, _ := c.repo.GetAccountByLabel(ctx, IntegrationGoogleMail, LabelMain)
	if mail.LastErrorCode != "" {
		t.Errorf("mail account marked %q", mail.LastErrorCode)
	}
}

// No 403 means a missing scope (Google's errors page): every 403 reason and every
// 429 keeps the rows and synced-at, sets provider_unreachable, and the next tick
// retries. A later good sync sets ok with one integration.refresh row.
func TestCalendarSyncAny403Or429IsUnreachable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		reason string
	}{{403, "userRateLimitExceeded"}, {403, "rateLimitExceeded"}, {403, "quotaExceeded"}, {403, "forbiddenForNonOrganizer"}, {403, "insufficientPermissions"}, {403, "somethingNew"}, {429, "rateLimitExceeded"}} {
		t.Run(fmt.Sprintf("%d %s", tc.status, tc.reason), func(t *testing.T) {
			c := newCalEnv(t)
			c.connectMain(t, addrA)
			if err := c.syncer.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			_, at := c.stored(t)
			c.now = c.now.Add(15 * time.Minute)
			c.fake.set(tc.status, fmt.Sprintf(`{"error":{"code":%d,"errors":[{"reason":%q,"message":%q}]}}`, tc.status, tc.reason, plantedAddr), nil)
			r0 := c.refreshRows(t)
			c.syncer.Sync(ctx)
			o, code := c.status(t)
			if o != "unreachable" || code != "provider_unreachable" || o == "scope_missing" {
				t.Errorf("status %q %q", o, code)
			}
			if rows, at2 := c.stored(t); len(rows) != 1 || !at2.Equal(at) {
				t.Errorf("rows or synced-at changed: %v %v", rows, at2)
			}
			if c.refreshRows(t) != r0+1 {
				t.Errorf("%d integration.refresh rows", c.refreshRows(t)-r0)
			}
			// The next tick retries (no state blocks it) and a good answer clears it.
			c.fake.set(0, "", nil)
			calls := c.fake.calls
			c.now = c.now.Add(15 * time.Minute)
			c.syncer.Sync(ctx)
			if c.fake.calls != calls+1 {
				t.Error("the next tick did not call Google")
			}
			if o, code := c.status(t); o != "ok" || code != "" {
				t.Errorf("after a good sync %q %q", o, code)
			}
			if c.refreshRows(t) != r0+2 {
				t.Errorf("%d integration.refresh rows after recovery", c.refreshRows(t)-r0)
			}
			if _, at3 := c.stored(t); !at3.After(at) {
				t.Error("synced-at did not move on the good sync")
			}
		})
	}
}

// A 401 on the events call drops the cached short-lived credential, so the next
// tick renews it with a token call.
func TestCalendarSync401DropsTheCachedAccessCredential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.syncer.Sync(ctx)
	calls := c.idp.refreshCall
	c.fake.set(401, `{"error":{"code":401}}`, nil)
	c.syncer.Sync(ctx)
	c.fake.set(0, "", nil)
	c.syncer.Sync(ctx)
	if c.idp.refreshCall <= calls {
		t.Error("the next sync reused the refused access credential")
	}
	if o, _ := c.status(t); o != "ok" {
		t.Errorf("status %q", o)
	}
}

// Edit (b), oauth_exchange.go accessFor: a refresh answer that lists the granted
// scopes is checked; one that does not is not "missing".
func TestRefreshRechecksTheGrantedScopes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	ref := c.mainRef(t)
	if err := c.connectAs(t, IntegrationGoogleMail, LabelMain, addrB); err != nil {
		t.Fatal(err)
	}
	if err := c.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-1"); err != nil {
		t.Fatal(err)
	}
	cached := func() bool { _, ok := c.oc.cache.get(cacheKey(IntegrationGoogleCalendar, ref)); return ok }

	// The exact scopes, and no scope field: both keep working and stay ok.
	c.expire()
	if _, err := c.oc.accessFor(ctx, IntegrationGoogleCalendar, ref); err != nil {
		t.Fatalf("exact scopes: %v", err)
	}
	c.expire()
	c.idp.omitRefreshScope = true
	if _, err := c.oc.accessFor(ctx, IntegrationGoogleCalendar, ref); err != nil {
		t.Fatalf("no scope field: %v", err)
	}
	if o, _ := c.status(t); o != "ok" {
		t.Errorf("an answer with no scope field changed the status to %q", o)
	}
	c.idp.omitRefreshScope = false

	// A list lacking a registry scope: scope_missing, nothing cached, no events call.
	c.idp.scope = scopesGoogleCalendar[0]
	c.expire()
	if _, err := c.oc.accessFor(ctx, IntegrationGoogleCalendar, ref); !errors.Is(err, ErrConnectAgain) {
		t.Fatalf("a missing scope = %v", err)
	}
	if o, code := c.status(t); o != "scope_missing" || code != "scope_missing" || cached() {
		t.Errorf("status %q %q cached %v", o, code, cached())
	}
	r0, ev := c.refreshRows(t), c.fake.calls
	c.syncer.Sync(ctx)
	if c.fake.calls != ev {
		t.Error("an events call was made on an account whose refresh lacked a scope")
	}
	// A sync that fails before the events call writes no provider_unreachable over it.
	if o, _ := c.status(t); o != "scope_missing" {
		t.Errorf("status after the sync %q", o)
	}
	if c.refreshRows(t) != r0 {
		t.Errorf("a repeat of the same status wrote %d audit rows", c.refreshRows(t)-r0)
	}

	// No scope field leaves an existing scope_missing in place.
	c.idp.scope = ""
	c.idp.omitRefreshScope = true
	c.expire()
	if _, err := c.oc.accessFor(ctx, IntegrationGoogleCalendar, ref); err != nil {
		t.Fatalf("no scope field after scope_missing: %v", err)
	}
	if o, _ := c.status(t); o != "scope_missing" {
		t.Errorf("an answer with no scope field cleared scope_missing: %q", o)
	}
	// An answer that lists every scope clears it.
	c.idp.omitRefreshScope = false
	c.expire()
	if _, err := c.oc.accessFor(ctx, IntegrationGoogleCalendar, ref); err != nil {
		t.Fatal(err)
	}
	if o, _ := c.status(t); o != "ok" {
		t.Errorf("status after the full list %q", o)
	}

	// Gmail and Zoho refreshes keep working, with and without the field.
	for _, g := range []struct{ grant, label string }{{IntegrationGoogleMail, LabelMain}, {IntegrationZohoMail, LabelCompany}} {
		a, _ := c.repo.GetAccountByLabel(ctx, g.grant, g.label)
		for _, omit := range []bool{false, true} {
			c.expire()
			c.idp.omitRefreshScope = omit
			if _, err := c.oc.accessFor(ctx, g.grant, a.AccountRef); err != nil {
				t.Errorf("%s omit=%v: %v", g.grant, omit, err)
			}
		}
	}
	c.idp.omitRefreshScope = false
	// Zoho's connect-time note about unreported scopes is untouched by a refresh.
	if z, _ := c.repo.GetAccountByLabel(ctx, IntegrationZohoMail, LabelCompany); z.LastErrorCode != "" {
		t.Errorf("zoho row %q", z.LastErrorCode)
	}
}

func TestZohoUnreportedNoteSurvivesARefreshWithoutScopes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.idp.omitScope = true
	if err := c.connectAs(t, IntegrationZohoMail, LabelCompany, "acct-2"); err != nil {
		t.Fatal(err)
	}
	a, _ := c.repo.GetAccountByLabel(ctx, IntegrationZohoMail, LabelCompany)
	if a.LastErrorCode != ErrCodeScopeUnreported {
		t.Fatalf("connect note %q", a.LastErrorCode)
	}
	c.expire()
	c.idp.omitRefreshScope = true
	if _, err := c.oc.accessFor(ctx, IntegrationZohoMail, a.AccountRef); err != nil {
		t.Fatal(err)
	}
	if a2, _ := c.repo.GetAccountByLabel(ctx, IntegrationZohoMail, LabelCompany); a2.LastErrorCode != ErrCodeScopeUnreported {
		t.Errorf("note after refresh %q", a2.LastErrorCode)
	}
}

// Test button, edit (c), oauth_probe.go: a 403 or 429 is provider unreachable
// with a retry, never scope_missing; 401 is still reconnect.
func TestTestButton403Or429IsUnreachableNeverScopeMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, status := range []int{403, 429} {
		c := newCalEnv(t)
		c.connectMain(t, addrA)
		c.idp.probeStatus = status
		out, err := c.oc.TestAccount(ctx, IntegrationGoogleCalendar, LabelMain, actorFor())
		if err != nil || out != "unreachable" {
			t.Fatalf("%d: %q %v", status, out, err)
		}
		if o, code := c.status(t); o != "unreachable" || code != "provider_unreachable" {
			t.Errorf("%d: status %q %q", status, o, code)
		}
		// The next test (after the 10 s gap) retries and clears it.
		c.idp.probeStatus = 0
		c.now = c.now.Add(time.Minute)
		if out, _ := c.oc.TestAccount(ctx, IntegrationGoogleCalendar, LabelMain, actorFor()); out != "ok" {
			t.Errorf("%d: retry gave %q", status, out)
		}
	}
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.idp.probeStatus = 401
	if out, _ := c.oc.TestAccount(ctx, IntegrationGoogleCalendar, LabelMain, actorFor()); out != "reconnect" {
		t.Errorf("401 gave %q", out)
	}
	// A refresh-time scope_missing keeps its own word on the button.
	c = newCalEnv(t)
	c.connectMain(t, addrA)
	c.idp.scope = scopesGoogleCalendar[0]
	c.expire()
	if out, _ := c.oc.TestAccount(ctx, IntegrationGoogleCalendar, LabelMain, actorFor()); out != "scope_missing" {
		t.Errorf("a refresh that lacked a scope gave %q", out)
	}
}

func TestCalendarTimesUseThePinnedZone(t *testing.T) {
	t.Parallel()
	loc, err := clock.Load("America/Winnipeg")
	if err != nil {
		t.Fatal(err)
	}
	// The pinned tzdb has one change in 2026, forward on 2026-03-08 (a 23-hour
	// day), so the expectations are built from the same zone, not typed offsets.
	local := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, loc).UTC() }
	from, to := time.Date(2026, 2, 1, 0, 0, 0, 0, loc), time.Date(2027, 2, 1, 0, 0, 0, 0, loc)
	ev := func(id, status, transp string, s, e google.Time) google.Event {
		return google.Event{ID: id, Status: status, Summary: "Fictional " + id, Start: s, End: e, Transparency: transp}
	}
	dt := func(v string) google.Time { return google.Time{DateTime: v} }
	d := func(v string) google.Time { return google.Time{Date: v} }
	rows := calendarRows([]google.Event{
		ev("offset", "confirmed", "", dt("2026-12-01T09:00:00-05:00"), dt("2026-12-01T10:30:00-05:00")),
		ev("utc", "confirmed", "", dt("2026-12-01T15:00:00Z"), dt("2026-12-01T16:00:00Z")),
		ev("allday", "confirmed", "", d("2026-12-25"), d("2026-12-26")),
		ev("dst-day", "confirmed", "", d("2026-03-08"), d("2026-03-09")),
		ev("free", "confirmed", "transparent", dt("2026-12-02T09:00:00-05:00"), dt("2026-12-02T10:00:00-05:00")),
		ev("maybe", "tentative", "", dt("2026-12-03T09:00:00-05:00"), dt("2026-12-03T10:00:00-05:00")),
		ev("gone", "cancelled", "", dt("2026-12-04T09:00:00-05:00"), dt("2026-12-04T10:00:00-05:00")),
		ev("outside", "confirmed", "", dt("2028-01-01T09:00:00Z"), dt("2028-01-01T10:00:00Z")),
		ev("nobody", "confirmed", "", google.Time{}, google.Time{}),
		ev("reversed", "confirmed", "", dt("2026-12-05T10:00:00Z"), dt("2026-12-05T09:00:00Z")),
	}, loc, from, to)
	by := map[string]repository.CalendarRow{}
	for _, r := range rows {
		by[r.ID] = r
	}
	for _, skipped := range []string{"gone", "outside", "nobody", "reversed"} {
		if _, ok := by[skipped]; ok {
			t.Errorf("%s was kept", skipped)
		}
	}
	at := func(id string, s, e time.Time, allDay, busy bool) {
		t.Helper()
		r, ok := by[id]
		if !ok {
			t.Errorf("%s missing", id)
			return
		}
		if !r.Start.Equal(s) || !r.End.Equal(e) || r.AllDay != allDay || r.Busy != busy {
			t.Errorf("%s: %v-%v allday %v busy %v", id, r.Start, r.End, r.AllDay, r.Busy)
		}
	}
	at("offset", time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC), false, true)
	at("utc", time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC), false, true)
	at("allday", local(2026, 12, 25, 0, 0), local(2026, 12, 26, 0, 0), true, true)
	at("dst-day", local(2026, 3, 8, 0, 0), local(2026, 3, 9, 0, 0), true, true)
	if r := by["dst-day"]; r.End.Sub(r.Start) != 23*time.Hour {
		t.Errorf("the day the clocks move forward is %v long", r.End.Sub(r.Start))
	}
	at("free", time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC), false, false)
	at("maybe", time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC), false, true)
}

func TestCapTitleKeepsValidUTF8Within1KiB(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 700) // 1400 bytes
	got := capTitle(long)
	if len(got) > 1024 || !strings.HasPrefix(long, got) || strings.ToValidUTF8(got, "") != got {
		t.Errorf("len %d", len(got))
	}
	if capTitle("a\xffb") != "ab" {
		t.Error("invalid UTF-8 kept")
	}
}

// Nothing secret or personal reaches a log line, an audit row, the saved rows or
// the sync.db file bytes, on success and on every failure.
func TestCalendarSyncLeaksNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	huge := `{"items":[{"id":"e","summary":"` + strings.Repeat("a", 2<<20) + `"}]}`
	manyPages := func(f *calendarFake) {} // set below
	_ = manyPages
	cases := []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{"success", 0, "", nil},
		{"401", 401, `{"error":"` + plantedAddr + `"}`, nil},
		{"403", 403, `{"error":{"message":"` + plantedAddr + `"}}`, nil},
		{"500", 500, plantedAddr, nil},
		{"timeout", 0, "", &url.Error{Op: "Get", URL: "https://www.googleapis.com" + eventsPath + "?fields=" + plantedAddr, Err: errors.New("timeout")}},
		{"oversize page", 0, huge, nil},
		{"too many pages", 0, `{"items":[{"id":"e","summary":"x"}],"nextPageToken":"p"}`, nil},
		{"bad json", 0, `{"items":[` + plantedAddr, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCalEnv(t)
			c.connectMain(t, plantedAddr)
			c.fake.set(tc.status, tc.body, tc.err)
			c.syncer.Sync(ctx)
			var sink bytes.Buffer
			sink.Write(c.logs.Bytes())
			sink.Write(dumpAll(t, c.oauthEnv))
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if b, err := os.ReadFile(c.sdb + suffix); err == nil {
					sink.Write(b)
				}
			}
			for _, bad := range []string{plantedAddr, "pat.planted", "acc-", "Room 9", "primary/events", "googleapis"} {
				// "acc-" is the fake's access credential prefix: it may appear in the
				// fake's own token log only if the code logged it.
				if strings.Contains(sink.String(), bad) {
					t.Errorf("%s: %q reached a sink", tc.name, bad)
				}
			}
			if tc.name == "success" {
				if rows, _ := c.stored(t); len(rows) != 1 {
					t.Fatalf("stored %v", rows)
				}
				// The planted address was in description, organizer, creator and attendees:
				// none was requested or stored (checked above on the file bytes).
			}
		})
	}
}

// Only 10 pages of 250: a window that still has a page token after the cap is
// refused whole and keeps the old rows.
func TestCalendarSyncTooManyPagesKeepsOldRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.syncer.Sync(ctx)
	_, at := c.stored(t)
	c.now = c.now.Add(15 * time.Minute)
	c.fake.set(0, `{"items":[{"id":"zz","summary":"new","start":{"dateTime":"2026-12-02T10:00:00Z"},"end":{"dateTime":"2026-12-02T11:00:00Z"}}],"nextPageToken":"more"}`, nil)
	c.syncer.Sync(ctx)
	rows, at2 := c.stored(t)
	if len(rows) != 1 || rows[0].ID != "ev-1" || !at2.Equal(at) {
		t.Errorf("rows %v at %v", rows, at2)
	}
	if o, _ := c.status(t); o != "unreachable" {
		t.Errorf("status %q", o)
	}
}

// Edit (a), oauth_connect.go: Disconnect and reconnect purge by account_ref.
func TestDisconnectPurgesThatAccountRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.syncer.Sync(ctx)
	ref := c.mainRef(t)
	other := repository.CalendarRow{ID: "keep", Start: c.now, End: c.now.Add(time.Hour), Busy: true, Title: "other ref"}
	if err := c.syncer.Store.ReplaceWindow(ctx, IntegrationGoogleCalendar, "some-other-ref", []repository.CalendarRow{other}, c.now); err != nil {
		t.Fatal(err)
	}
	if err := c.oc.Disconnect(ctx, IntegrationGoogleCalendar, LabelMain, actorFor()); err != nil {
		t.Fatal(err)
	}
	if rows, at, _ := c.syncer.Store.Day(ctx, IntegrationGoogleCalendar, ref, c.now.AddDate(0, 0, -30), c.now.AddDate(0, 0, 200)); len(rows) != 0 || !at.IsZero() {
		t.Errorf("the old ref still has rows %v %v", rows, at)
	}
	if rows, _, _ := c.syncer.Store.Day(ctx, IntegrationGoogleCalendar, "some-other-ref", c.now.AddDate(0, 0, -30), c.now.AddDate(0, 0, 200)); len(rows) != 1 {
		t.Errorf("another ref lost its rows: %v", rows)
	}
	if _, _, err := c.syncer.Stored(ctx, c.now, c.now.Add(time.Hour)); !errors.Is(err, ErrCalendarNotConnected) {
		t.Errorf("the reader after Disconnect: %v", err)
	}
	// A new connect gets a new ref and shows no old rows.
	c.connectMain(t, addrB)
	if c.mainRef(t) == ref {
		t.Fatal("the ref was reused after a disconnect")
	}
	if rows, at, err := c.syncer.Stored(ctx, c.now.AddDate(0, 0, -30), c.now.AddDate(0, 0, 200)); err != nil || len(rows) != 0 || !at.IsZero() {
		t.Errorf("a new connect shows %v %v %v", rows, at, err)
	}
}

func TestReconnectPurgesTheRefsRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.syncer.Sync(ctx)
	ref := c.mainRef(t)
	if rows, _ := c.stored(t); len(rows) != 1 {
		t.Fatalf("setup: %v", rows)
	}
	// The same label connects again as another (fictional) Google account.
	jobs := c.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'calendar.sync'`)
	c.now = c.now.Add(time.Second) // the key of a connect-time job holds the clock
	c.connectMain(t, addrB)
	if c.mainRef(t) != ref {
		t.Fatal("rule (a): the ref should be kept")
	}
	if rows, at := c.stored(t); len(rows) != 0 || !at.IsZero() {
		t.Errorf("the ref's rows survived a reconnect: %v %v", rows, at)
	}
	if n := c.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'calendar.sync'`); n != jobs+1 {
		t.Errorf("a reconnect queued %d syncs", n-jobs)
	}
	c.syncer.Sync(ctx)
	if rows, _ := c.stored(t); len(rows) != 1 {
		t.Errorf("the next sync did not fill it: %v", rows)
	}
}

func TestSweepPurgesOrphanRefs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.syncer.Sync(ctx)
	row := repository.CalendarRow{ID: "o", Start: c.now, End: c.now.Add(time.Hour), Busy: true, Title: "orphan"}
	if err := c.syncer.Store.ReplaceWindow(ctx, IntegrationGoogleCalendar, "ref-with-no-account", []repository.CalendarRow{row}, c.now); err != nil {
		t.Fatal(err)
	}
	if err := c.syncer.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	keys, _ := c.syncer.Store.Keys(ctx)
	if len(keys) != 1 || keys[0].AccountRef != c.mainRef(t) {
		t.Errorf("keys after the sweep: %v", keys)
	}
}

// A revoked grant's rows go on the next sweep, though no job runner (and so no
// end-of-jobs hook) ever existed.
func TestSweepPurgesRevokedGrantWithoutTheHook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	c.syncer.Sync(ctx)
	if _, err := c.gate.Revoke(ctx, IntegrationGoogleCalendar); err != nil {
		t.Fatal(err)
	}
	if keys, _ := c.syncer.Store.Keys(ctx); len(keys) == 0 {
		t.Fatal("the test expected the rows to survive a revoke with no hook")
	}
	if err := c.syncer.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if keys, _ := c.syncer.Store.Keys(ctx); len(keys) != 0 {
		t.Errorf("rows of a revoked grant: %v", keys)
	}
	if c.syncer.Connected(ctx) {
		t.Error("Connected after a revoke")
	}
}

// A sync in flight when Disconnect purges writes nothing for that ref afterwards.
func TestSyncInFlightWhenDisconnectedWritesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.connectMain(t, addrA)
	ref := c.mainRef(t)
	c.fake.mu.Lock()
	c.fake.gate, c.fake.entered = make(chan struct{}), make(chan struct{}, 1)
	gate, entered := c.fake.gate, c.fake.entered
	c.fake.mu.Unlock()
	done := make(chan struct{})
	go func() { c.syncer.Sync(ctx); close(done) }()
	<-entered
	disc := make(chan error, 1)
	go func() { disc <- c.oc.Disconnect(ctx, IntegrationGoogleCalendar, LabelMain, actorFor()) }()
	time.Sleep(50 * time.Millisecond) // the purge is waiting for the sync lock
	close(gate)
	<-done
	if err := <-disc; err != nil {
		t.Fatal(err)
	}
	if rows, at, _ := c.syncer.Store.Day(ctx, IntegrationGoogleCalendar, ref, c.now.AddDate(0, 0, -30), c.now.AddDate(0, 0, 200)); len(rows) != 0 || !at.IsZero() {
		t.Errorf("rows after a disconnect during a sync: %v %v", rows, at)
	}
}

func TestCalendarSyncDoesNothingWhenNotConnectedOrOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	c.syncer.Sync(ctx)
	if c.fake.calls != 0 || c.syncer.Connected(ctx) {
		t.Error("a sync ran with no account")
	}
	c.connectMain(t, addrA)
	if !c.syncer.Connected(ctx) {
		t.Fatal("not connected after connect")
	}
	c.gate.Revoke(ctx, IntegrationGoogleCalendar)
	c.syncer.Sync(ctx)
	if c.fake.calls != 0 {
		t.Error("a sync ran with the grant off")
	}
}

func TestEnqueueCalendarSyncDedupesPerQuarterHour(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCalEnv(t)
	now := time.Date(2026, 12, 22, 10, 3, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if err := EnqueueCalendarSync(ctx, c.repo, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'calendar.sync'`); n != 1 {
		t.Errorf("%d jobs in one quarter hour", n)
	}
	if err := EnqueueCalendarSync(ctx, c.repo, now.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := c.count(t, `SELECT COUNT(*) FROM jobs WHERE kind = 'calendar.sync'`); n != 2 {
		t.Errorf("%d jobs over two quarters", n)
	}
}
