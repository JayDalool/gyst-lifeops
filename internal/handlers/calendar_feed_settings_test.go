package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-220: the feed form needs the password, writes one audit row per change
// and shows the links once. Tokens here are made at run time; none is a literal.

const feedTestOrigin = "https://example.com" // httptest's default Host

type feedFixture struct {
	h      *Handler
	db     *sql.DB
	cookie *http.Cookie
	logs   *bytes.Buffer
	server http.Handler
}

func newFeedFixture(t *testing.T) *feedFixture {
	t.Helper()
	database := migratedTestDB(t)
	h := New(services.New(repository.New(database)), "../../web/templates")
	h.AllowPublicFeeds = true
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h.Auth = services.AuthConfig{PasswordHash: string(hash)}
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.Logger = logger
	f := &feedFixture{h: h, db: database, logs: logs, server: SecurityHeaders(RequestLog(logger, h.Authenticated()))}
	f.cookie = signIn(t, h)
	return f
}

func (f *feedFixture) post(t *testing.T, action, password string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"action": {action}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/settings/calendar-token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", feedTestOrigin)
	req.AddCookie(f.cookie)
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	f.server.ServeHTTP(rec, req)
	return rec
}

func (f *feedFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(f.cookie)
	rec := httptest.NewRecorder()
	f.server.ServeHTTP(rec, req)
	return rec
}

// feedRows is every audit row of the feed card, oldest first, as
// action/outcome/detail.
func (f *feedFixture) feedRows(t *testing.T) []string {
	t.Helper()
	rows, err := f.db.Query(`SELECT action || '/' || outcome || '/' || detail FROM audit_events WHERE target_ref = 'settings:calendar_feed' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *feedFixture) digest(t *testing.T) string {
	t.Helper()
	d, err := f.h.Service.Repo.GetSetting("calendar_feed_sha256")
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (f *feedFixture) settingsCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM app_settings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var feedLinkPattern = regexp.MustCompile(`/calendar/feed/([0-9a-f]{64})\.ics`)

// revealedToken is the token in the one answer that shows the links.
func revealedToken(t *testing.T, body string) string {
	t.Helper()
	m := feedLinkPattern.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no feed link in the answer")
	}
	return m[1]
}

func sha256HexOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// newFeedToken makes a feed token through the service, for the feed tests that
// only need one (GYST-220 changed how they get it, nothing else).
func newFeedToken(t *testing.T, h *Handler) string {
	t.Helper()
	token, _, err := h.Service.GenerateCalendarToken(context.Background(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: "session:test", Ingress: services.AuditIngressTailnet, TargetRef: "settings:calendar_feed",
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func assertNoFeedSecret(t *testing.T, where, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Errorf("%s holds a feed secret", where)
		}
	}
}

// c2: create, replace, revoke and revoke-when-off each need the password and
// write one row; c6: the links are on the one answer only.
func TestCalendarFeedFormLifecycle(t *testing.T) {
	f := newFeedFixture(t)

	rec := f.post(t, "generate", testPassword)
	if rec.Code != http.StatusOK {
		t.Fatalf("create = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Location") != "" {
		t.Fatal("the reveal redirected")
	}
	first := revealedToken(t, rec.Body.String())
	body := rec.Body.String()
	for _, want := range []string{
		feedTestOrigin + "/calendar/feed/" + first + ".ics",
		feedTestOrigin + "/calendar/feed/" + first + "/courses.ics",
		feedTestOrigin + "/calendar/feed/" + first + "/projects.ics",
		feedMsgCreated,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("reveal missing %q", want)
		}
	}
	if f.digest(t) != sha256HexOf(first) {
		t.Fatal("stored value is not the digest of the shown token")
	}
	if rows := f.feedRows(t); len(rows) != 1 || rows[0] != "settings.calendar_feed.create/success/" {
		t.Fatalf("rows after create = %v", rows)
	}

	// The next Settings page shows on, and no link.
	next := f.get(t, "/settings")
	if next.Code != 200 || strings.Contains(next.Body.String(), "/calendar/feed/") || !strings.Contains(next.Body.String(), `data-calendar-feed-state="on"`) {
		t.Fatalf("GET /settings after the reveal = %d, links shown or state wrong", next.Code)
	}
	assertNoFeedSecret(t, "later Settings page", next.Body.String(), first)

	rec = f.post(t, "generate", testPassword)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), feedMsgReplaced) {
		t.Fatalf("replace = %d", rec.Code)
	}
	second := revealedToken(t, rec.Body.String())
	if second == first {
		t.Fatal("replace showed the same token")
	}
	if f.feed(t, first) != 404 || f.feed(t, second) != 200 {
		t.Fatal("after replace: old must 404, new 200")
	}

	rec = f.post(t, "revoke", testPassword)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/settings?feed=off#calendar-feed" {
		t.Fatalf("revoke = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	for _, scope := range []string{".ics", "/courses.ics", "/projects.ics"} {
		if code := f.get(t, "/calendar/feed/"+second+scope).Code; code != 404 {
			t.Errorf("after revoke %s = %d, want 404", scope, code)
		}
	}
	rec = f.post(t, "revoke", testPassword)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/settings?feed=already_off#calendar-feed" {
		t.Fatalf("revoke when off = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if page := f.get(t, "/settings?feed=already_off"); !strings.Contains(page.Body.String(), feedMsgWasOff) {
		t.Error("already-off notice missing")
	}

	want := []string{
		"settings.calendar_feed.create/success/", "settings.calendar_feed.replace/success/",
		"settings.calendar_feed.revoke/success/", "settings.calendar_feed.revoke/success/already off",
	}
	if rows := f.feedRows(t); strings.Join(rows, " ") != strings.Join(want, " ") {
		t.Fatalf("rows = %v, want %v", rows, want)
	}

	// No audit column, log line or later page holds a token or its digest.
	secrets := []string{first, second, sha256HexOf(first), sha256HexOf(second)}
	events, _ := f.h.Service.Repo.RecentAuditEvents(context.Background(), 100)
	for _, e := range events {
		assertNoFeedSecret(t, "audit row "+e.Action, e.At+e.ActorRef+e.Ingress+e.Action+e.TargetRef+e.Outcome+e.Detail+e.RequestID, secrets...)
	}
	assertNoFeedSecret(t, "logs", f.logs.String(), secrets...)
}

func (f *feedFixture) feed(t *testing.T, token string) int {
	t.Helper()
	return f.get(t, "/calendar/feed/"+token+".ics").Code
}

// c2: no or wrong password is 401, one reauth.failed row, no change.
// Each case has its own fixture: a failure delays the next attempt (login
// throttle), which would answer 429 instead.
func TestCalendarFeedFormNeedsThePassword(t *testing.T) {
	for _, pw := range []string{"", "not the password"} {
		f := newFeedFixture(t)
		before := f.settingsCount(t)
		rec := f.post(t, "generate", pw)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), feedMsgPassword) {
			t.Fatalf("password %q: status %d", pw, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "/calendar/feed/") {
			t.Fatal("a refusal showed a link")
		}
		if rows := f.feedRows(t); len(rows) != 1 || rows[0] != "reauth.failed/failed/" {
			t.Fatalf("rows = %v", rows)
		}
		if f.digest(t) != "" || f.settingsCount(t) != before {
			t.Fatal("a refused post changed app_settings")
		}
	}
	// Revoke needs it too: the feed stays on.
	f := newFeedFixture(t)
	token := newFeedToken(t, f.h)
	if rec := f.post(t, "revoke", "wrong"); rec.Code != http.StatusUnauthorized || f.feed(t, token) != 200 {
		t.Fatalf("revoke with a wrong password = %d", rec.Code)
	}
	if rows := f.feedRows(t); len(rows) != 2 || rows[1] != "reauth.failed/failed/" {
		t.Fatalf("rows = %v", rows)
	}
}

// Same throttle as /settings/ai and /login: failures on one form block the other.
func TestCalendarFeedFormSharesTheLoginThrottle(t *testing.T) {
	f := newFeedFixture(t)
	for i := 0; i < 8; i++ {
		form := url.Values{"action": {"save"}, "password": {"wrong"}, "provider": {"openai"}}
		req := httptest.NewRequest(http.MethodPost, "/settings/ai", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(f.cookie)
		f.server.ServeHTTP(httptest.NewRecorder(), req)
	}
	if rec := f.post(t, "generate", testPassword); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("feed form after AI failures = %d, want 429", rec.Code)
	}
	if f.digest(t) != "" {
		t.Fatal("feed made while throttled")
	}
}

// Guards before any change: method, origin, action, body.
func TestCalendarFeedFormRefusals(t *testing.T) {
	f := newFeedFixture(t)
	cases := []struct {
		name   string
		action string
		mutate func(*http.Request)
		code   int
	}{
		{"foreign origin", "generate", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, 403},
		{"origin null", "generate", func(r *http.Request) { r.Header.Set("Origin", "null") }, 403},
		{"cross-site", "generate", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, 403},
		{"no origin", "generate", func(r *http.Request) { r.Header.Del("Origin") }, 400},
		{"no origin revoke", "revoke", func(r *http.Request) { r.Header.Del("Origin") }, 400},
		{"http non-loopback", "generate", func(r *http.Request) { r.Header.Set("Origin", "http://example.com") }, 400},
		{"unknown action", "rotate", nil, 400},
		{"empty action", "", nil, 400},
	}
	for _, c := range cases {
		var m []func(*http.Request)
		if c.mutate != nil {
			m = append(m, c.mutate)
		}
		rec := f.post(t, c.action, testPassword, m...)
		if rec.Code != c.code {
			t.Errorf("%s = %d, want %d", c.name, rec.Code, c.code)
		}
		if strings.Contains(rec.Body.String(), "/calendar/feed/") {
			t.Errorf("%s showed a link", c.name)
		}
	}
	if f.digest(t) != "" || len(f.feedRows(t)) != 0 {
		t.Fatalf("a refused post changed the feed or wrote rows: %v", f.feedRows(t))
	}

	// Plain http is fine on a loopback name (local dev), and links use it.
	req := func(r *http.Request) { r.Host = "localhost:8080"; r.Header.Set("Origin", "http://localhost:8080") }
	rec := f.post(t, "generate", testPassword, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "http://localhost:8080/calendar/feed/") {
		t.Fatalf("loopback http = %d", rec.Code)
	}
	// Turning off over plain http still works.
	if rec := f.post(t, "revoke", testPassword, func(r *http.Request) { r.Header.Set("Origin", "http://example.com") }); rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke over http = %d, want 303", rec.Code)
	}

	get := httptest.NewRequest(http.MethodGet, "/settings/calendar-token", nil)
	get.AddCookie(f.cookie)
	recGet := httptest.NewRecorder()
	f.server.ServeHTTP(recGet, get)
	if recGet.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", recGet.Code)
	}
	big := f.post(t, "generate", testPassword, func(r *http.Request) {
		big := url.Values{"action": {"generate"}, "password": {testPassword}, "pad": {strings.Repeat("a", 20<<10)}}.Encode()
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(big)), int64(len(big))
	})
	if big.Code != http.StatusBadRequest {
		t.Errorf("oversized body = %d, want 400", big.Code)
	}
}

// The links come from the checked Origin, not from Host and X-Forwarded-Proto.
func TestCalendarFeedLinksUseTheCheckedOrigin(t *testing.T) {
	f := newFeedFixture(t)
	rec := f.post(t, "generate", testPassword, func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "http") })
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), feedTestOrigin+"/calendar/feed/") || strings.Contains(rec.Body.String(), "http://example.com/calendar/feed/") {
		t.Fatalf("links not built from the Origin (status %d)", rec.Code)
	}
}

type failingFeed struct{ calendarFeedChanger }

var errForcedFeed = errors.New("forced feed failure")

func (failingFeed) GenerateCalendarToken(context.Context, repository.AuditEvent) (string, repository.CalendarFeedChange, error) {
	return "", "", errForcedFeed
}
func (failingFeed) RevokeCalendarToken(context.Context, repository.AuditEvent) (repository.CalendarFeedChange, error) {
	return "", errForcedFeed
}

// A change that fails: fixed 500 text, no links, one failed row, nothing else.
func TestCalendarFeedFormFailureIsFixedTextAndOneFailedRow(t *testing.T) {
	f := newFeedFixture(t)
	f.h.feedService = failingFeed{f.h.Service}
	before := f.settingsCount(t)
	for i, c := range []struct{ action, row string }{
		{"generate", "settings.calendar_feed.create/failed/"},
		{"revoke", "settings.calendar_feed.revoke/failed/"},
	} {
		rec := f.post(t, c.action, testPassword)
		if rec.Code != 500 || strings.TrimSpace(rec.Body.String()) != feedMsgFailed {
			t.Fatalf("%s failure = %d %q", c.action, rec.Code, rec.Body.String())
		}
		if rows := f.feedRows(t); len(rows) != i+1 || rows[i] != c.row {
			t.Fatalf("rows = %v", rows)
		}
	}
	if f.settingsCount(t) != before || f.digest(t) != "" {
		t.Fatal("a failed change changed app_settings")
	}
	if strings.Contains(f.logs.String(), errForcedFeed.Error()) {
		t.Error("the error text reached the log")
	}
}

// c6: the feed's own answers hold no token beyond the ICS, and the log has none.
func TestCalendarFeedAnswersAndLogsHoldNoToken(t *testing.T) {
	f := newFeedFixture(t)
	token := newFeedToken(t, f.h)
	wrong := strings.Repeat("0", 64)
	for _, path := range []string{"/calendar/feed/" + wrong + ".ics", "/calendar/feed/" + token + "/secrets.ics"} {
		rec := f.get(t, path)
		if rec.Code != 404 {
			t.Fatalf("%s = %d", path, rec.Code)
		}
		assertNoFeedSecret(t, "404 body", rec.Body.String(), token, wrong)
	}
	if f.feed(t, token) != 200 {
		t.Fatal("feed did not open")
	}
	assertNoFeedSecret(t, "logs", f.logs.String(), token, wrong, sha256HexOf(token))
}

// c6 headers on every feed answer: no-referrer and no-store. Settings keeps
// same-origin: no-referrer there makes its forms post Origin: null, which
// requireSameOrigin refuses (403).
func TestCalendarFeedHeaders(t *testing.T) {
	f := newFeedFixture(t)
	token := newFeedToken(t, f.h)
	feedCases := map[string]*httptest.ResponseRecorder{
		"200":       f.get(t, "/calendar/feed/"+token+".ics"),
		"404 token": f.get(t, "/calendar/feed/"+strings.Repeat("1", 64)+".ics"),
		"404 scope": f.get(t, "/calendar/feed/"+token+"/nope.ics"),
		"trailing":  f.get(t, "/calendar/feed/"+token+".ics/"),
	}
	post := httptest.NewRequest(http.MethodPost, "/calendar/feed/"+token+".ics", nil)
	rec405 := httptest.NewRecorder()
	f.server.ServeHTTP(rec405, post)
	feedCases["405"] = rec405
	// Forced 500: the feed's tables are gone after the token check.
	if _, err := f.db.Exec(`DROP TABLE learning_blocks`); err != nil {
		t.Fatal(err)
	}
	feedCases["500"] = f.get(t, "/calendar/feed/"+token+"/courses.ics")
	wantCode := map[string]int{"200": 200, "404 token": 404, "404 scope": 404, "trailing": 200, "405": 405, "500": 500}
	for name, rec := range feedCases {
		if rec.Code != wantCode[name] {
			t.Errorf("feed %s: status %d", name, rec.Code)
		}
		if rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("feed %s: Referrer-Policy %q, Cache-Control %q", name, rec.Header().Get("Referrer-Policy"), rec.Header().Get("Cache-Control"))
		}
	}

	f2 := newFeedFixture(t)
	pages := map[string]*httptest.ResponseRecorder{
		"GET /settings": f2.get(t, "/settings"),
		"reveal":        f2.post(t, "generate", testPassword),
		"revoke":        f2.post(t, "revoke", testPassword),
		"bad action":    f2.post(t, "rotate", testPassword),
		"wrong pw":      f2.post(t, "generate", "wrong"),
	}
	for name, rec := range pages {
		if rec.Header().Get("Referrer-Policy") != "same-origin" {
			t.Errorf("%s: Referrer-Policy %q, want same-origin", name, rec.Header().Get("Referrer-Policy"))
		}
		if name != "GET /settings" && rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", name, rec.Header().Get("Cache-Control"))
		}
	}
	for _, path := range []string{"/login", "/today", "/calendar.ics"} {
		if rp := f2.get(t, path).Header().Get("Referrer-Policy"); rp != "same-origin" {
			t.Errorf("%s: Referrer-Policy %q", path, rp)
		}
	}
}

func TestFeedPathSpellings(t *testing.T) {
	for path, want := range map[string]bool{
		"/calendar/feed/x.ics": true, "//calendar//feed/x": true, "/calendar/feed": true, "/calendar/feed/": true,
		"/calendar.ics": false, "/calendar/feedx": false, "/settings/calendar-token": false, "/": false, "/courses/calendar.ics": false,
	} {
		if feedPath(path) != want {
			t.Errorf("feedPath(%q) = %v", path, !want)
		}
	}
}
