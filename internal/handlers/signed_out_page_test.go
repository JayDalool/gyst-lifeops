package handlers

// GYST-189 (spec a4): the styled "You were signed out" page for a same-origin form post with no valid session.
// Every value is fictional. Requests go through RequestLog and Authenticated as the app wires them.

import (
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/services"
)

const (
	soOrigin  = "http://example.com" // httptest.NewRequest's Host
	soReferer = soOrigin + "/health/nutrition?q=fictional-zqx#f"
)

// soHeaders is the header set a browser sends for a same-origin form post; over replaces or ("" value) removes.
func soHeaders(over map[string]string) map[string]string {
	h := map[string]string{
		"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "same-origin",
		"Origin": soOrigin, "Referer": soReferer,
	}
	for k, v := range over {
		h[k] = v
	}
	return h
}

func countTasks(t *testing.T, rig *logRig) int {
	t.Helper()
	var n int
	if err := rig.db.QueryRow(`SELECT COUNT(*) FROM tasks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func isSignedOut(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusUnauthorized && strings.Contains(rec.Body.String(), "You were signed out")
}

func signInHref(t *testing.T, body string) string {
	t.Helper()
	m := regexp.MustCompile(`<a class="gyst-state-btn" href="([^"]*)">Sign in</a>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no Sign in link in %q", body)
	}
	return m[1]
}

// c1: absent, forged, expired and revoked sessions all get the page, and nothing is saved.
func TestSignedOutPageForADocumentPost(t *testing.T) {
	rig := newLogRig(t)
	good := rig.signIn(t)
	expired := rig.signIn(t)
	revoked := rig.signIn(t)
	if _, err := rig.h.Service.RevokeSession(revoked.Value); err != nil {
		t.Fatal(err)
	}
	cases := map[string]*http.Cookie{
		"absent": nil, "forged": {Name: sessionCookieName, Value: "forged-fictional"}, "revoked": revoked,
	}
	before := countTasks(t, rig)
	for name, cookie := range cases {
		rec := rig.page(http.MethodPost, "/tasks/new", cookie, soHeaders(nil))
		body := rec.Body.String()
		if !isSignedOut(rec) {
			t.Errorf("%s: %d %q", name, rec.Code, body)
			continue
		}
		for _, want := range []string{`<h1 class="gyst-state8-title">You were signed out</h1>`, "Your last change was not saved. Sign in and do it again.", "<title>Signed out · GYST</title>", "#i-out"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s", name, want)
			}
		}
	}
	// Expired by the real session lifetime, not a copied literal.
	now := rig.h.Service.Clock.Now()
	rig.h.Service.Clock.Now = func() time.Time { return now.Add(services.SessionLifetime + time.Hour) }
	if rec := rig.page(http.MethodPost, "/tasks/new", expired, soHeaders(nil)); !isSignedOut(rec) {
		t.Errorf("expired: %d %q", rec.Code, rec.Body.String())
	}
	rig.h.Service.Clock.Now = func() time.Time { return now }
	// The write never ran for any of them, and a valid session is not shown the signed-out page.
	if got := countTasks(t, rig); got != before {
		t.Errorf("tasks %d -> %d", before, got)
	}
	r := rig.page(http.MethodPost, "/tasks/new", good, soHeaders(nil))
	if isSignedOut(r) {
		t.Error("a valid session got the signed-out page")
	}
}

// c1/c2: signing in from the link lands on the form's page by GET and replays nothing.
func TestSignedOutSignInDoesNotReplayThePost(t *testing.T) {
	rig := newLogRig(t)
	before := countTasks(t, rig)
	rec := rig.page(http.MethodPost, "/tasks/new", nil, soHeaders(nil))
	href := signInHref(t, rec.Body.String())
	if href != "/login?next=%2Fhealth%2Fnutrition" {
		t.Fatalf("href %q", href)
	}
	if g := rig.page(http.MethodGet, href, nil, nil); g.Code != http.StatusOK || strings.Contains(g.Body.String(), "zqx") {
		t.Errorf("login page %d", g.Code)
	}
	login := rig.do(rig.form(http.MethodPost, href, url.Values{"password": {testPassword}}, nil))
	if login.Code != http.StatusSeeOther || login.Header().Get("Location") != "/health/nutrition" {
		t.Errorf("login: %d %q", login.Code, login.Header().Get("Location"))
	}
	if countTasks(t, rig) != before {
		t.Error("the post was replayed")
	}
}

// c2: only a path on this site, never the query or fragment.
func TestSignedOutNext(t *testing.T) {
	rig := newLogRig(t)
	cases := map[string]struct{ referer, origin, want string }{
		"path only":      {soReferer, soOrigin, "/login?next=%2Fhealth%2Fnutrition"},
		"scheme differs": {"https://example.com/health/nutrition", soOrigin, "/login"},
		"port differs":   {"http://example.com:8443/health/nutrition", soOrigin, "/login"},
		"other host":     {"http://evil.example/health/nutrition", soOrigin, "/login"},
		"double slash":   {soOrigin + "//evil.example/x", soOrigin, "/login"},
		"backslash":      {soOrigin + "/%5cevil", soOrigin, "/login"},
		"malformed":      {"http://[bad", soOrigin, "/login"},
		"missing":        {"", soOrigin, "/login"},
		"login itself":   {soOrigin + "/login?next=%2Ftasks", soOrigin, "/login"},
		"root":           {soOrigin + "/", soOrigin, "/login?next=%2F"},
	}
	for name, c := range cases {
		rec := rig.page(http.MethodPost, "/tasks/new", nil, soHeaders(map[string]string{"Referer": c.referer, "Origin": c.origin}))
		if !isSignedOut(rec) {
			t.Errorf("%s: %d", name, rec.Code)
			continue
		}
		if got := signInHref(t, rec.Body.String()); got != c.want {
			t.Errorf("%s: href %q, want %q", name, got, c.want)
		}
		if strings.Contains(rec.Body.String(), "zqx") {
			t.Errorf("%s: typed text on the page", name)
		}
	}
}

// c3: anything not proven to be a browser form post keeps today's exact answer.
func TestSignedOutKeepsTodaysAnswers(t *testing.T) {
	rig := newLogRig(t)
	const text = "session expired\n"
	const jsonBody = `{"error":"unauthorized"}` + "\n"
	cases := []struct {
		name, method, path string
		over               map[string]string
		code               int
		body               string
	}{
		{"api", "POST", "/api/x", nil, 401, jsonBody},
		{"api root", "POST", "/api/", nil, 401, text},
		{"cors", "POST", "/tasks/new", map[string]string{"Sec-Fetch-Mode": "cors"}, 401, jsonBody},
		{"no-cors", "POST", "/tasks/new", map[string]string{"Sec-Fetch-Mode": "no-cors"}, 401, text},
		{"same-origin mode", "POST", "/tasks/new", map[string]string{"Sec-Fetch-Mode": "same-origin"}, 401, text},
		{"dest iframe", "POST", "/tasks/new", map[string]string{"Sec-Fetch-Dest": "iframe"}, 401, text},
		{"dest empty", "POST", "/tasks/new", map[string]string{"Sec-Fetch-Dest": "empty"}, 401, text},
		{"no fetch metadata", "POST", "/tasks/new", map[string]string{"Sec-Fetch-Mode": "", "Sec-Fetch-Dest": "", "Sec-Fetch-Site": ""}, 401, text},
		{"accept json", "POST", "/tasks/new", map[string]string{"Accept": "application/json"}, 401, text},
		{"accept any", "POST", "/tasks/new", map[string]string{"Accept": "*/*"}, 401, text},
		{"accept none", "POST", "/tasks/new", map[string]string{"Accept": ""}, 401, text},
		{"html refused", "POST", "/tasks/new", map[string]string{"Accept": "application/json, text/html;q=0"}, 401, text},
		{"PUT", "PUT", "/tasks/new", nil, 401, text},
		{"PATCH", "PATCH", "/tasks/new", nil, 401, text},
		{"DELETE", "DELETE", "/tasks/new", nil, 401, text},
	}
	for _, c := range cases {
		rec := rig.page(c.method, c.path, nil, soHeaders(c.over))
		if rec.Code != c.code || rec.Body.String() != c.body {
			t.Errorf("%s: %d %q", c.name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Vary") != "Cookie" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", c.name, rec.Header())
		}
		if rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("%s: type %q", c.name, rec.Header().Get("Content-Type"))
		}
	}
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		rec := rig.page(m, "/tasks", nil, soHeaders(nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?next=%2Ftasks" || strings.Contains(rec.Body.String(), "signed out") {
			t.Errorf("%s: %d %q", m, rec.Code, rec.Header().Get("Location"))
		}
	}
	// An exempt route is not answered by the page.
	if rec := rig.page(http.MethodPost, "/login", nil, soHeaders(nil)); isSignedOut(rec) {
		t.Error("/login got the signed-out page")
	}
}

// c4: headers and content of the page, and the fallback when rendering fails.
func TestSignedOutPageHeadersAndContent(t *testing.T) {
	rig := newLogRig(t)
	rec := rig.page(http.MethodPost, "/tasks/new", nil, soHeaders(nil))
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("Vary") != "Cookie" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(h.Get("Content-Type"), "text/html") || h.Get("Set-Cookie") != "" {
		t.Errorf("headers %v", h)
	}
	body := rec.Body.String()
	if n := strings.Count(body, "<a "); n != 1 {
		t.Errorf("%d links", n)
	}
	for _, banned := range []string{"gyst-tabbar", "gyst-brand", "<form", "<input", "role=\"alert\"", "autofocus", "zqx", "fictional"} {
		if strings.Contains(body, banned) {
			t.Errorf("page holds %s", banned)
		}
	}
	// Swap in a template that fails at Execute: today's text, and a log line with no request data.
	saved := signedOutPage
	t.Cleanup(func() { signedOutPage = saved })
	signedOutPage = template.Must(template.New("x").Funcs(template.FuncMap{"boom": func() (string, error) { return "", errors.New("boom") }}).Parse(`{{boom}}`))
	rec = rig.page(http.MethodPost, "/tasks/new", nil, soHeaders(nil))
	if rec.Code != 401 || rec.Body.String() != "session expired\n" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("fallback: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}

// c5: a post that is not provably same-origin learns exactly what it learns today.
func TestSignedOutCrossSiteKeepsText(t *testing.T) {
	rig := newLogRig(t)
	for name, over := range map[string]map[string]string{
		"cross-site":   {"Sec-Fetch-Site": "cross-site", "Origin": "http://evil.example"},
		"same-site":    {"Sec-Fetch-Site": "same-site"},
		"origin evil":  {"Origin": "http://evil.example"},
		"origin null":  {"Origin": "null"},
		"origin gone":  {"Origin": ""},
		"sibling host": {"Origin": "http://app.example.com"},
		"origin junk":  {"Origin": "ftp://example.com"},
		"origin path":  {"Origin": "http://user@example.com"},
		"origin case":  {"Origin": "http://EXAMPLE.com"}, // Host compare is exact, like the same-origin guard
	} {
		rec := rig.page(http.MethodPost, "/tasks/new", nil, soHeaders(over))
		if rec.Code != 401 || rec.Body.String() != "session expired\n" || rec.Header().Get("Cache-Control") != "no-store" ||
			rec.Header().Get("Vary") != "Cookie" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("%s: %d %q %v", name, rec.Code, rec.Body.String(), rec.Header())
		}
	}
}
