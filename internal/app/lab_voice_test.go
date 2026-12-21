package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// GYST-293: the lab's files under /static/lab/ are served only while
// GYST_LAB_VOICE=1, and then never from a cache. The real vosk files are not
// in git (the image build fetches them), so a stub tree stands in.
func labStaticApp(t *testing.T, on bool) *App {
	t.Helper()
	root := t.TempDir()
	static := filepath.Join(root, "static")
	// The lab folder is a sibling of the static root, never inside it.
	for name, body := range map[string]string{
		"lab_static/vosk/vosk.js":                            "// stub\n",
		"lab_static/vosk/vosk-model-small-en-us-0.15.tar.gz": "stub model",
		"static/css/styles.css":                              "body{}",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(appTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{DBPath: filepath.Join(t.TempDir(), "lab.db"), MigrationsDir: "../../migrations", TemplateDir: "../../web/templates", StaticDir: static, PasswordHash: string(hash), LabVoice: on})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func TestLabStaticIs404WhileTheFlagIsOff(t *testing.T) {
	a := labStaticApp(t, false)
	for _, path := range []string{"/static/lab/vosk/vosk.js", "/static/lab/vosk/vosk-model-small-en-us-0.15.tar.gz", "/static/lab/", "/static/lab%2Fvosk/vosk.js", "/static/lab%2fvosk%2fvosk.js", "/static/lab%2Fvosk%2Fvosk.js"} { // /static/lab without the slash is the mux own 307 to /static/lab/
		rec := probe(a, http.MethodGet, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("flag off: GET %s = %d, want 404", path, rec.Code)
		}
	}
	if rec := probe(a, http.MethodGet, "/static/css/styles.css", nil); rec.Code != http.StatusOK {
		t.Errorf("other static files must still be served: %d", rec.Code)
	}
}

func TestLabStaticIsServedNoStoreWhileTheFlagIsOn(t *testing.T) {
	a := labStaticApp(t, true)
	rec := probe(a, http.MethodGet, "/static/lab/vosk/vosk.js", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET vosk.js = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("vosk.js Content-Type = %q", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("vosk.js served without nosniff")
	}
	model := probe(a, http.MethodGet, "/static/lab/vosk/vosk-model-small-en-us-0.15.tar.gz", nil)
	for name, r := range map[string]*httptest.ResponseRecorder{"vosk.js": rec, "model": model} {
		if r.Code != http.StatusOK || r.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d, Cache-Control %q, want 200 and no-store", name, r.Code, r.Header().Get("Cache-Control"))
		}
	}
	// Every other static file keeps its normal caching (no header of its own).
	if cc := probe(a, http.MethodGet, "/static/css/styles.css", nil).Header().Get("Cache-Control"); cc != "" {
		t.Errorf("styles.css Cache-Control = %q, want none (unchanged)", cc)
	}
}

// The lab page itself, through the whole app chain: signed out it is the login
// redirect whatever the flag says, and the global policy rides on the answer.
func TestLabVoicePageThroughTheAppChainSignedOut(t *testing.T) {
	for _, on := range []bool{false, true} {
		a := labStaticApp(t, on)
		rec := probe(a, http.MethodGet, "/lab/voice", nil)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?next=%2Flab%2Fvoice" {
			t.Errorf("flag %v: GET /lab/voice = %d to %q", on, rec.Code, rec.Header().Get("Location"))
		}
		if csp := rec.Header().Get("Content-Security-Policy-Report-Only"); strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "blob:") {
			t.Errorf("flag %v: the signed-out redirect carries the lab policy: %s", on, csp)
		}
		if pp := rec.Header().Get("Permissions-Policy"); !strings.Contains(pp, "microphone=()") {
			t.Errorf("flag %v: Permissions-Policy = %q", on, pp)
		}
	}
}

// Structural rule (GYST-293 security re-check): the lab files are not under the
// /static/ file root at all, so no spelling of a /static/ path reaches them,
// flag on or off. The decision cannot depend on a path being cleaned the same
// way twice.
func TestLabFilesAreNotUnderThePlainStaticRoot(t *testing.T) {
	err := filepath.WalkDir("../../web/static", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := strings.ToLower(d.Name())
		if strings.Contains(name, "vosk") || strings.HasSuffix(name, ".wasm") || strings.HasSuffix(name, ".tar.gz") || (d.IsDir() && name == "lab") {
			t.Errorf("%s is under the plain static root; lab files belong in web/lab_static", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	a := labStaticApp(t, true)
	for _, path := range []string{"/static/lab%2Fvosk/vosk.js", "/static/%2Flab/vosk/vosk.js", "/static/.%2Flab/vosk/vosk.js", "/static/%2E/lab/vosk/vosk.js", "/static/css/..%2Flab%2Fvosk%2Fvosk.js", "/static/vosk/vosk.js"} {
		if rec := probe(a, http.MethodGet, path, nil); rec.Code == http.StatusOK {
			t.Errorf("flag on: GET %s = 200; only /static/lab/ may serve the lab files", path)
		}
	}
}

// The lab static answers carry no-store from the lab handler itself, not from
// the outer PrivateResponses layer (which also marks any path with a percent
// escape private, so an escaped spelling would show no-store by accident).
func TestLabStaticHandlerSetsNoStoreItself(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "vosk"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vosk", "vosk.js"), []byte("// stub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	on := httptest.NewRecorder()
	labStatic(true, dir).ServeHTTP(on, httptest.NewRequest(http.MethodGet, "/static/lab/vosk/vosk.js", nil))
	if on.Code != http.StatusOK || on.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("flag on, handler alone: %d, Cache-Control %q, want 200 and no-store", on.Code, on.Header().Get("Cache-Control"))
	}
	off := httptest.NewRecorder()
	labStatic(false, dir).ServeHTTP(off, httptest.NewRequest(http.MethodGet, "/static/lab/vosk/vosk.js", nil))
	if off.Code != http.StatusNotFound {
		t.Errorf("flag off, handler alone: %d, want 404", off.Code)
	}
	// Through the whole app with the flag on: the dot-segment spellings are not
	// served at all (404), and a normal static file keeps no Cache-Control of its own.
	a := labStaticApp(t, true)
	for _, path := range []string{"/static/%2e/lab/vosk/vosk.js", "/static/css/%2e%2e/lab/vosk/vosk.js"} {
		if rec := probe(a, http.MethodGet, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("flag on: GET %s = %d, want 404", path, rec.Code)
		}
	}
	if cc := probe(a, http.MethodGet, "/static/css/styles.css", nil).Header().Get("Cache-Control"); cc != "" {
		t.Errorf("styles.css Cache-Control = %q, want none (unchanged)", cc)
	}
}
