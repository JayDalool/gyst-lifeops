package app

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

const wantImmutable = "private, max-age=31536000, immutable"

func realStatic(t *testing.T) (http.Handler, *assetPins) {
	t.Helper()
	pins, err := loadAssetPins("../../web/static")
	if err != nil {
		t.Fatal(err)
	}
	files := http.StripPrefix("/static/", http.FileServer(http.Dir("../../web/static")))
	return pins.wrap(files), pins
}

func do(h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// c1: the list of files that get the long header is the ledger's linked map,
// and each one gets exactly this header on GET 200, HEAD and a 304.
func TestEligibleStaticFilesGetTheLongHeader(t *testing.T) {
	h, pins := realStatic(t)
	if len(pins.linked) < 30 {
		t.Fatalf("ledger lists too few files: %d", len(pins.linked))
	}
	paths := make([]string, 0, len(pins.linked))
	for p := range pins.linked {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		url := "/static/" + p + "?v=" + pins.linked[p]
		t.Log("eligible: " + url)
		get := do(h, http.MethodGet, url, nil)
		if get.Code != 200 || get.Header().Get("Cache-Control") != wantImmutable || get.Header().Get("X-Gyst-Asset") != "immutable" {
			t.Fatalf("%s GET: %d %q %q", url, get.Code, get.Header().Values("Cache-Control"), get.Header().Get("X-Gyst-Asset"))
		}
		head := do(h, http.MethodHead, url, nil)
		if head.Code != 200 || head.Header().Get("Cache-Control") != wantImmutable {
			t.Fatalf("%s HEAD: %d %q", url, head.Code, head.Header().Values("Cache-Control"))
		}
		lm := get.Header().Get("Last-Modified")
		if lm == "" {
			t.Fatalf("%s has no Last-Modified", url)
		}
		nm := do(h, http.MethodGet, url, map[string]string{"If-Modified-Since": lm})
		if nm.Code != 304 || nm.Header().Get("Cache-Control") != wantImmutable {
			t.Fatalf("%s 304: %d %q", url, nm.Code, nm.Header().Values("Cache-Control"))
		}
	}
}

// c1/c2: every other /static answer keeps what it sends today (no header here).
func TestIneligibleStaticAnswersKeepTodaysHeaders(t *testing.T) {
	h, pins := realStatic(t)
	const css = "css/ui-nav.css"
	pin := pins.linked[css]
	cases := []struct {
		name, method, url string
		hdr               map[string]string
		code              int
	}{
		{"old pin", "GET", "/static/" + css + "?v=old-1", nil, 200},
		{"no v", "GET", "/static/" + css, nil, 200},
		{"extra key", "GET", "/static/" + css + "?v=" + pin + "&x=1", nil, 200},
		{"key before", "GET", "/static/" + css + "?x=1&v=" + pin, nil, 200},
		{"repeated v", "GET", "/static/" + css + "?v=" + pin + "&v=" + pin, nil, 200},
		{"encoded v", "GET", "/static/" + css + "?%76=" + pin, nil, 200},
		{"empty v", "GET", "/static/" + css + "?v=", nil, 200},
		{"escaped slash", "GET", "/static/css%2Fui-nav.css?v=" + pin, nil, 200},
		{"POST", "POST", "/static/" + css + "?v=" + pin, nil, 200},
		{"range 206", "GET", "/static/" + css + "?v=" + pin, map[string]string{"Range": "bytes=0-9"}, 206},
		{"404", "GET", "/static/css/nope.css?v=x", nil, 404},
		{"listing", "GET", "/static/css/", nil, 200},
		{"301 dir", "GET", "/static/css", nil, 301},
		{"index redirect", "GET", "/static/css/index.html", nil, 301},
		{"unversioned favicon", "GET", "/static/favicon.svg", nil, 200},
		{"three module", "GET", "/static/js/vendor/three.module.js", nil, 200},
		{"three core", "GET", "/static/js/vendor/three.core.js", nil, 200},
		{"ledger itself", "GET", "/static/asset-pins.json?v=1", nil, 200},
		{"service worker", "GET", "/static/service-worker.js?v=1", nil, 200},
	}
	for _, c := range cases {
		rec := do(h, c.method, c.url, c.hdr)
		if rec.Code != c.code {
			t.Errorf("%s: status %d, want %d", c.name, rec.Code, c.code)
		}
		if got := rec.Header().Values("Cache-Control"); len(got) != 0 {
			t.Errorf("%s: Cache-Control %q, want none", c.name, got)
		}
		if rec.Header().Get("X-Gyst-Asset") != "" {
			t.Errorf("%s: marker sent", c.name)
		}
	}
}

// The ledger names the bytes a pin stands for. A file edited under its old pin
// is not eligible, so a year-long copy of the old bytes can never be made.
func TestEditedFileUnderItsOldPinIsNotEligible(t *testing.T) {
	dir := t.TempDir()
	body := []byte("a{color:red}")
	if err := os.MkdirAll(filepath.Join(dir, "css"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "css", "a.css"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	ledger := `{"linked":{"css/a.css":"p1"},"history":{"css/a.css?v=p1":"` + hex.EncodeToString(sum[:]) + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "asset-pins.json"), []byte(ledger), 0o644); err != nil {
		t.Fatal(err)
	}
	build := func() http.Handler {
		p, err := loadAssetPins(dir)
		if err != nil {
			t.Fatal(err)
		}
		return p.wrap(http.StripPrefix("/static/", http.FileServer(http.Dir(dir))))
	}
	if got := do(build(), "GET", "/static/css/a.css?v=p1", nil).Header().Get("Cache-Control"); got != wantImmutable {
		t.Fatalf("matching bytes: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "css", "a.css"), []byte("a{color:blue}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := do(build(), "GET", "/static/css/a.css?v=p1", nil).Header().Get("Cache-Control"); got != "" {
		t.Fatalf("edited bytes under old pin got %q", got)
	}
}

func TestNoLedgerMeansNothingIsEligible(t *testing.T) {
	p, err := loadAssetPins(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := p.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	if got := do(h, "GET", "/static/css/a.css?v=p1", nil).Header().Get("Cache-Control"); got != "" {
		t.Fatalf("got %q", got)
	}
}

// Every versioned URL a page, the 404 page, a stylesheet, a script or the
// worker links is the ledger's linked pin, so a page never asks for a file the
// browser may not keep. assistant.html's stale hv3-13 is the one known gap (that
// page belongs to another ticket) and its secretary files are not in the ledger
// yet; the lab page is served by the lab handler. Those two pages only cost a refetch.
func TestEveryLinkedURLMatchesTheLedger(t *testing.T) {
	_, pins := realStatic(t)
	re := regexp.MustCompile(`/static/([A-Za-z0-9_./-]+)\?v=([A-Za-z0-9._-]+)`)
	var files []string
	for _, root := range []string{"../../web/templates", "../../web/static", "../handlers"} {
		_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() {
				return nil
			}
			if strings.HasSuffix(p, "assistant.html") || strings.HasSuffix(p, "lab_voice.html") || strings.Contains(p, "testdata") || strings.HasSuffix(p, "_test.go") || strings.Contains(p, "/vendor/") || strings.HasSuffix(p, "asset-pins.json") {
				return nil
			}
			switch filepath.Ext(p) {
			case ".html", ".go", ".css", ".js":
				files = append(files, p)
			}
			return nil
		})
	}
	seen := map[string]bool{}
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			seen[m[1]] = true
			want, ok := pins.linked[m[1]]
			if ok && want == m[2] {
				continue
			}
			t.Errorf("%s links %s?v=%s; ledger has %q", f, m[1], m[2], want)
		}
	}
	for p := range pins.linked {
		if !seen[p] {
			t.Errorf("ledger lists %s but nothing links it", p)
		}
		if strings.Contains(p, "three.") {
			t.Errorf("three.js must stay out of the ledger: %s", p)
		}
	}
}

// The Caddy rule matches on the marker and writes this literal; the two must be one string.
func TestCaddyfileLiteralMatchesGo(t *testing.T) {
	raw, err := os.ReadFile("../../Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `Cache-Control "`+wantImmutable+`"`) || assetCacheControl != wantImmutable {
		t.Fatalf("Caddyfile and Go constant differ")
	}
	if !strings.Contains(string(raw), "match header X-Gyst-Asset immutable") {
		t.Fatal("Caddyfile has no marker match")
	}
}

// c4: through the real mux, nothing outside /static gets the long header, signed in or not.
func TestPrivateAnswersNeverGetTheLongHeader(t *testing.T) {
	a := healthzApp(t)
	cookie := signInThroughMux(t, a.Handler)
	server := httptest.NewServer(a.Handler)
	defer server.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 10 * time.Second}
	for _, path := range []string{"/today", "/health", "/health/nutrition", "/api/today", "/calendar/feed/fictional-invalid.ics", "/no-such-page", "/service-worker.js", "/favicon.ico", "/manifest.webmanifest", "/static/js/vendor/three.module.js", "/static/css/ui-nav.css?v=old-1"} {
		for _, signed := range []bool{true, false} {
			req, _ := http.NewRequest("GET", server.URL+path, nil)
			if signed {
				req.AddCookie(cookie)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			for _, v := range resp.Header.Values("Cache-Control") {
				if strings.Contains(v, "immutable") || strings.Contains(v, "max-age=31536000") {
					t.Errorf("%s signed=%v: %q", path, signed, v)
				}
			}
			if resp.Header.Get("X-Gyst-Asset") != "" {
				t.Errorf("%s: marker", path)
			}
		}
	}
	// and the real mux does serve a linked file with the header
	pins, err := loadAssetPins("../../web/static")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(server.URL + "/static/css/ui-nav.css?v=" + pins.linked["css/ui-nav.css"])
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Cache-Control") != wantImmutable {
		t.Fatalf("mux does not wrap /static: %q", resp.Header.Values("Cache-Control"))
	}
}
