package handlers

// GYST-215: each test pins one sign-in line that no other test pinned before. Undo the line it names and
// the test fails. Every value is fictional.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func postLogin(h *Handler, target string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.Authenticated().ServeHTTP(rec, r)
	return rec
}

// c1 (auth.go:111): the query next is filtered on GET (signed in and signed out) and on POST.
func TestLoginQueryNextIsFiltered(t *testing.T) {
	h := authHandler(t)
	cookie := signIn(t, h)
	for _, hostile := range hostileLocalPaths {
		q := "?next=" + url.QueryEscape(hostile)
		if rec := loginGet(h, q, cookie); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("GET signed in next=%q: %d %q", hostile, rec.Code, rec.Header().Get("Location"))
		}
		if body := loginGet(h, q).Body.String(); strings.Contains(body, `name="next"`) {
			t.Errorf("GET signed out next=%q kept a hidden next", hostile)
		}
		if rec := postLogin(h, "/login"+q, url.Values{"password": {testPassword}}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("POST query next=%q: %d %q", hostile, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := loginGet(h, "?next=%2Ftasks", cookie); rec.Header().Get("Location") != "/tasks" {
		t.Errorf("own next lost: %q", rec.Header().Get("Location"))
	}
}

// c1 (auth.go:134): the form next is filtered.
func TestLoginFormNextIsFiltered(t *testing.T) {
	h := authHandler(t)
	for _, hostile := range hostileLocalPaths {
		rec := postLogin(h, "/login", url.Values{"password": {testPassword}, "next": {hostile}})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("form next=%q: %d %q", hostile, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := postLogin(h, "/login", url.Values{"password": {testPassword}, "next": {"/tasks"}}); rec.Header().Get("Location") != "/tasks" {
		t.Errorf("own form next lost: %q", rec.Header().Get("Location"))
	}
}

// c1 (middleware.go:168) and c2 (middleware.go:154).
func TestDenyUnauthenticatedFiltersNextAndVaries(t *testing.T) {
	h := authHandler(t)
	deny := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.Authenticated().ServeHTTP(rec, r)
		return rec
	}
	// Every hostile path, set on the URL directly so that control characters can be tried too.
	for _, hostile := range hostileLocalPaths {
		r := httptest.NewRequest(http.MethodGet, "/tasks", nil)
		if hostile == "" {
			continue // an empty request target is the root path, which is safe to return to
		}
		r.URL = &url.URL{Opaque: hostile} // RequestURI() then returns the hostile text unescaped
		if rec := deny(r); rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "next=") {
			t.Errorf("GET %q: %d %q, want a redirect to /login without next", hostile, rec.Code, rec.Header().Get("Location"))
		}
	}
	for target, want := range map[string]string{
		"//evil.example/x":  "/login",
		"/%5cevil.example":  "/login",
		"/tasks?status=all": "/login?next=%2Ftasks%3Fstatus%3Dall",
	} {
		rec := deny(httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
			t.Errorf("GET %s: %d %q, want %q", target, rec.Code, rec.Header().Get("Location"), want)
		}
	}
	for _, tc := range []struct{ method, path, mode string }{
		{http.MethodGet, "/today", ""}, {http.MethodGet, "/api/push/vapid-key", ""},
		{http.MethodPost, "/tasks", ""}, {http.MethodGet, "/today", "cors"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(""))
		if tc.mode != "" {
			r.Header.Set("Sec-Fetch-Mode", tc.mode)
		}
		rec := httptest.NewRecorder()
		h.Authenticated().ServeHTTP(rec, r)
		if rec.Header().Get("Vary") != "Cookie" {
			t.Errorf("%s %s mode=%q: Vary %q, want Cookie", tc.method, tc.path, tc.mode, rec.Header().Get("Vary"))
		}
	}
}

// c3 (middleware.go:143): the page-view flag exists only after the session check and the origin guard.
func TestPageViewFlagOnlyAfterSessionCheck(t *testing.T) {
	h := authHandler(t)
	cookie := signIn(t, h)
	nav := func(method string, c *http.Cookie, extra map[string]string) *respRecorder {
		r := httptest.NewRequest(method, "/no-such-page", strings.NewReader(""))
		r.Header.Set("Accept", pageAccept)
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.Header.Set("Sec-Fetch-Dest", "document")
		for k, v := range extra {
			r.Header.Set(k, v)
		}
		if c != nil {
			r.AddCookie(c)
		}
		rec := &respRecorder{ResponseWriter: httptest.NewRecorder(), status: http.StatusOK}
		h.Authenticated().ServeHTTP(rec, r)
		return rec
	}
	if rec := nav(http.MethodGet, nil, nil); rec.page != nil {
		t.Error("no session: the page-view flag was set")
	}
	if rec := nav(http.MethodGet, &http.Cookie{Name: sessionCookieName, Value: "forged-fictional"}, nil); rec.page != nil {
		t.Error("forged cookie: the page-view flag was set")
	}
	if rec := nav(http.MethodPost, cookie, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.status != http.StatusForbidden || rec.page != nil {
		t.Errorf("cross-site post: status %d, flag set %v", rec.status, rec.page != nil)
	}
	if rec := nav(http.MethodGet, cookie, nil); rec.page == nil {
		t.Error("control: a signed-in page view must be flagged")
	}
}

// c4 (auth.go:169): the password comes from the body only.
func TestLoginPasswordNeverReadFromURL(t *testing.T) {
	h := authHandler(t)
	q := "/login?password=" + url.QueryEscape(testPassword)
	// Each case is its own client: a failure delays the same client's next attempt (TestThrottleDelaySequence).
	for name, tc := range map[string]struct {
		cf   string
		form url.Values
	}{"empty body": {"198.51.100.21", url.Values{}}, "other field": {"198.51.100.22", url.Values{"next": {"/tasks"}}}} {
		r := httptest.NewRequest(http.MethodPost, q, strings.NewReader(tc.form.Encode()))
		r.Host = publicHost
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Forwarded-For", "192.0.2.7")
		r.Header.Set("CF-Connecting-IP", tc.cf)
		rec := httptest.NewRecorder()
		h.Authenticated().ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized || hasSession(rec) {
			t.Errorf("%s: password in the URL signed in: %d", name, rec.Code)
		}
	}
}

// c4 (auth.go:167): a server error after admission releases the limiter slot.
func TestLoginSlotReleasedAfterServerError(t *testing.T) {
	rig := newLogRig(t)
	rig.breakTable(t, "sessions")
	const host, peer, cf = publicHost, "192.0.2.7", "198.51.100.9"
	if rec := post(rig.h, host, peer, cf, testPassword); rec.Code != http.StatusInternalServerError {
		t.Fatalf("broken sessions table: %d, want 500", rec.Code)
	}
	if rec := post(rig.h, host, peer, cf, "wrong-fictional"); rec.Code != http.StatusUnauthorized {
		t.Errorf("next attempt after a 500: %d, want 401 (the slot leaked)", rec.Code)
	}
}

// c5 (auth.go:120): SignedOut is computed from the cookie header and AuthDisabled only.
func TestSignedOutReadsTheCookieOnly(t *testing.T) {
	src, err := os.ReadFile("auth.go")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), "auth.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	ast.Inspect(f, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "SignedOut" {
			return true
		}
		found++
		ast.Inspect(kv.Value, func(m ast.Node) bool {
			switch x := m.(type) {
			case *ast.CallExpr:
				if fn, ok := x.Fun.(*ast.Ident); !ok || fn.Name != "sessionToken" {
					t.Errorf("SignedOut calls something other than sessionToken")
				}
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); !ok || id.Name != "h" || x.Sel.Name != "AuthDisabled" {
					t.Errorf("SignedOut reads %s", x.Sel.Name)
				}
			case *ast.Ident:
				switch x.Name {
				case "h", "r", "sessionToken", "AuthDisabled":
				default:
					t.Errorf("SignedOut names %s", x.Name)
				}
			}
			return true
		})
		return true
	})
	if found != 1 {
		t.Fatalf("auth.go holds %d SignedOut struct fields, want exactly 1", found)
	}
	// S1: no other write to SignedOut (an assignment after the literal would escape the check above).
	ast.Inspect(f, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok {
			for _, lhs := range as.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "SignedOut" {
					t.Errorf("SignedOut is assigned outside the struct literal")
				}
			}
		}
		return true
	})
}

// Extra beyond c1 (state_pages.go:79-80): the retry and back links keep safeNextPath. Back is already
// filtered inside sameHostReferer, so only the source shape can show its own safeNextPath going.
// Why no behaviour test for back: sameHostReferer already refuses everything safeNextPath refuses (both end
// in isLocalPath), so the outer safeNextPath call is a second line of defence and no input can tell the two
// apart. Only the shape check below notices if that call is removed (GYST-215 mutation M12).
func TestPageViewLinksAreFiltered(t *testing.T) {
	flag := func(target, referer string) *pageView {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Header.Set("Accept", pageAccept)
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		rec := &respRecorder{ResponseWriter: httptest.NewRecorder(), status: http.StatusOK}
		markPageView(rec, r, normalizePath(r.URL.Path))
		return rec.page
	}
	for _, target := range []string{"//evil.example/x", "/%5cevil.example"} {
		if p := flag(target, ""); p == nil || p.retry != "" {
			t.Errorf("retry for %q: %+v", target, p)
		}
	}
	if p := flag("/tasks?status=all", "/tasks"); p == nil || p.retry != "/tasks?status=all" || p.back != "/tasks" {
		t.Errorf("control: %+v", p)
	}
	src, err := os.ReadFile("state_pages.go")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), "state_pages.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if id, isID := cl.Type.(*ast.Ident); !isID || id.Name != "pageView" {
			return true
		}
		for _, e := range cl.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k := kv.Key.(*ast.Ident).Name
			if k != "retry" && k != "back" {
				continue
			}
			call, ok := kv.Value.(*ast.CallExpr)
			if !ok {
				seen[k] = false
				continue
			}
			fn, isID := call.Fun.(*ast.Ident)
			seen[k] = isID && fn.Name == "safeNextPath"
		}
		return true
	})
	for _, k := range []string{"retry", "back"} {
		if !seen[k] {
			t.Errorf("pageView.%s is not set through safeNextPath", k)
		}
	}
}

// Required back-link check (tech review): the 500 page for a form post draws the back link from
// state_pages.go:145 (href="{{.Back}}"), fed by :176 (Back: rec.page.back) and :180-181 (fallback /today).
func TestBackLinkHrefInTemplate(t *testing.T) {
	const line = `<a class="gyst-state-btn" href="{{.Back}}">Go back</a>`
	src, err := os.ReadFile("state_pages.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), line); n != 1 {
		t.Errorf("state_pages.go holds the back link %d times, want exactly 1: %s", n, line)
	}
	render := func(back string) string {
		under := httptest.NewRecorder()
		rw := &respRecorder{ResponseWriter: under, page: &pageView{post: true, back: back}}
		if !writeStatePage(rw, http.StatusInternalServerError, false) {
			t.Fatal("the post error page did not render")
		}
		return under.Body.String()
	}
	if body := render("/tasks?status=all"); strings.Count(body, `href="/tasks?status=all">Go back</a>`) != 1 {
		t.Errorf("back link does not carry page.back: %s", body)
	}
	if body := render(""); strings.Count(body, `href="/today">Go back</a>`) != 1 {
		t.Errorf("empty back must fall back to /today: %s", body)
	}
}
