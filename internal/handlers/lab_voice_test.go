package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// GYST-293: the VX-1 voice lab page. These tests pin who can reach it, which
// headers its 200 answer (and only that) carries, what its scripts may do and
// that the vendored pins in git agree with each other.

const (
	globalCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self'; connect-src 'self'; font-src 'self'; worker-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	globalPP  = "camera=(), microphone=(), geolocation=(), payment=(), usb=()"
	labCSP    = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self'; connect-src 'self'; font-src 'self'; worker-src 'self' blob:; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	labPP     = "camera=(), microphone=(self), geolocation=(), payment=(), usb=()"
)

// labChain is the production wrapping order of the handler around Authenticated.
func labChain(t *testing.T, on bool) (http.Handler, *http.Cookie) {
	t.Helper()
	h := authHandler(t)
	h.LabVoice = on
	return SecurityHeaders(PrivateResponses(h.Authenticated())), signIn(t, h)
}

func labDo(chain http.Handler, method, target string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	chain.ServeHTTP(rec, req)
	return rec
}

func wantGlobalHeaders(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Security-Policy-Report-Only"); got != globalCSP {
		t.Errorf("%s: CSP = %q, want the global policy", what, got)
	}
	if got := rec.Header().Get("Permissions-Policy"); got != globalPP {
		t.Errorf("%s: Permissions-Policy = %q, want the global one", what, got)
	}
	if rec.Header().Get("Content-Security-Policy") != "" {
		t.Errorf("%s: enforcing CSP header sent in the report-only phase", what)
	}
}

func TestLabVoiceFlagAndRoutes(t *testing.T) {
	off, cookieOff := labChain(t, false)
	on, cookieOn := labChain(t, true)

	rec := labDo(off, http.MethodGet, "/lab/voice", cookieOff)
	if rec.Code != http.StatusNotFound {
		t.Errorf("flag off: GET /lab/voice = %d, want 404", rec.Code)
	}
	wantGlobalHeaders(t, "flag off 404", rec)

	rec = labDo(on, http.MethodGet, "/lab/voice", cookieOn)
	if rec.Code != http.StatusOK {
		t.Fatalf("flag on: GET /lab/voice = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Security-Policy-Report-Only"); got != labCSP {
		t.Errorf("lab CSP = %q", got)
	}
	if got := rec.Header().Get("Permissions-Policy"); got != labPP {
		t.Errorf("lab Permissions-Policy = %q", got)
	}
	if rec.Header().Get("Content-Security-Policy") != "" {
		t.Error("enforcing CSP header sent in the report-only phase")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("lab page Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	body := rec.Body.String()
	for _, src := range []string{"/static/lab/vosk/vosk.js", "/static/js/lab-voice-score.js", "/static/js/lab-voice.js"} {
		if !strings.Contains(body, `src="`+src) {
			t.Errorf("page does not load %s", src)
		}
	}

	// HEAD is the same answer without a body.
	rec = labDo(on, http.MethodHead, "/lab/voice", cookieOn)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Permissions-Policy") != labPP {
		t.Errorf("HEAD /lab/voice = %d, body %d bytes, PP %q", rec.Code, rec.Body.Len(), rec.Header().Get("Permissions-Policy"))
	}

	// Near misses never get the lab policy: the exact raw path or a plain 404 with the global headers.
	for _, target := range []string{"/lab", "/lab/", "/lab/voice/", "/lab/voice/x", "/lab/other", "/lab%2Fvoice", "/lab/voice/..", "/LAB/voice", "/lab//voice"} {
		rec = labDo(on, http.MethodGet, target, cookieOn)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, rec.Code)
		}
		wantGlobalHeaders(t, "GET "+target, rec)
	}

	// Other methods: 405 listing the two that work, global headers.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rec = labDo(on, method, "/lab/voice", cookieOn)
		if method == http.MethodPost || method == http.MethodPut || method == http.MethodDelete || method == http.MethodPatch {
			// A same-origin guard may answer first for a request without an Origin; either way never the lab policy.
			if rec.Code == http.StatusMethodNotAllowed && rec.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s /lab/voice: Allow = %q, want \"GET, HEAD\"", method, rec.Header().Get("Allow"))
			}
		}
		wantGlobalHeaders(t, method+" /lab/voice", rec)
	}
	rec = labDo(on, http.MethodPost, "/lab/voice", cookieOn)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /lab/voice = %d, want 405", rec.Code)
	}
}

// Security vet GYST-293 (d): a signed-out browser GET goes to the login page
// with the original path kept, whether the lab is on or off, so the page does
// not reveal that it exists; the redirect carries the global policy.
func TestLabVoiceSignedOutBrowserGet(t *testing.T) {
	for _, on := range []bool{true, false} {
		chain, _ := labChain(t, on)
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := labDo(chain, method, "/lab/voice", nil)
			if rec.Code != http.StatusSeeOther {
				t.Errorf("flag %v %s signed out = %d, want 303", on, method, rec.Code)
			}
			if got := rec.Header().Get("Location"); got != "/login?next=%2Flab%2Fvoice" {
				t.Errorf("flag %v %s Location = %q, want /login?next=%%2Flab%%2Fvoice", on, method, got)
			}
			wantGlobalHeaders(t, "signed out", rec)
		}
	}
}

// Security vet GYST-293 (a): when the page fails to render, whether the
// template cannot be read or it fails half way through, the answer is a 500
// with the exact global headers. The lab grant belongs to a finished 200 only.
func TestLabVoiceRenderFailureKeepsGlobalHeaders(t *testing.T) {
	cases := map[string]string{
		"template missing":      "",
		"fails while executing": `{{define "content"}}<p>half a page</p>{{template "no.such.template" .}}{{end}}`,
		"fails on a nil lookup": `{{define "content"}}<p>half a page</p>{{.Missing.Field}}{{end}}`,
	}
	for name, page := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			real, err := filepath.Glob("../../web/templates/*.html")
			if err != nil || len(real) == 0 {
				t.Fatalf("no templates: %v", err)
			}
			for _, f := range real {
				if filepath.Base(f) == "lab_voice.html" {
					continue
				}
				b, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if page != "" {
				if err := os.WriteFile(filepath.Join(dir, "lab_voice.html"), []byte(page), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := authHandler(t)
			h.LabVoice = true
			h.TemplateDir = dir
			chain := SecurityHeaders(PrivateResponses(h.Authenticated()))
			rec := labDo(chain, http.MethodGet, "/lab/voice", signIn(t, h))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
			}
			wantGlobalHeaders(t, name, rec)
			if strings.Contains(rec.Body.String(), "half a page") || strings.Contains(rec.Body.String(), "<html") {
				t.Errorf("a half-rendered page reached the browser: %q", rec.Body.String())
			}
		})
	}
}

// The lab script and its scorer may not talk to anything or keep anything:
// results are read on screen and copied by hand (plan a7).
func TestLabVoiceScriptsMakeNoRequestAndStoreNothing(t *testing.T) {
	script := readLabFile(t, "../../web/static/js/lab-voice.js")
	scorer := readLabFile(t, "../../web/static/js/lab-voice-score.js")
	m := regexp.MustCompile(`(?m)^\s*var MODEL_URL = '([^']+)';`).FindStringSubmatch(script)
	if m == nil || !strings.HasPrefix(m[1], "/static/lab/vosk/") {
		t.Fatalf("MODEL_URL must be a constant under /static/lab/vosk/: %v", m)
	}
	sums := readLabFile(t, "../../web/static/lab/vosk/SHA256SUMS")
	if !strings.Contains(sums, "  "+strings.TrimPrefix(m[1], "/static/lab/vosk/")+"\n") {
		t.Errorf("MODEL_URL %s is not a file pinned in SHA256SUMS", m[1])
	}
	for _, bad := range []string{"fetch(", "XMLHttpRequest", "sendBeacon", "WebSocket", "EventSource", ".submit(", "localStorage", "sessionStorage", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "http:", "https:", "importScripts", "eval(", "new Function"} {
		for name, src := range map[string]string{"lab-voice.js": script, "lab-voice-score.js": scorer} {
			if strings.Contains(src, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
	page := readLabFile(t, "../../web/templates/lab_voice.html")
	for _, bad := range []string{"<form", "http:", "https:", "<iframe", "<link", "<img"} {
		if strings.Contains(page, bad) {
			t.Errorf("lab_voice.html contains %q", bad)
		}
	}
	for _, m := range regexp.MustCompile(`(?i)<script\b[^>]*>`).FindAllString(page, -1) {
		if !strings.Contains(m, ` src="/static/`) {
			t.Errorf("script tag is not a file of this origin: %s", m)
		}
	}
}

// Not in production navigation (plan a8): no list, tile or search entry leads to /lab.
func TestLabIsInNoNavigation(t *testing.T) {
	h := authHandler(t)
	h.LabVoice = true
	for _, p := range allPages {
		if strings.HasPrefix(p.URL, "/lab") {
			t.Errorf("allPages lists %s", p.URL)
		}
	}
	for _, p := range h.pagesNow() {
		if strings.HasPrefix(p.URL, "/lab") {
			t.Errorf("pagesNow lists %s", p.URL)
		}
	}
	for _, q := range []string{"lab", "voice", "vosk", "microphone"} {
		for _, p := range matchPages(h.pagesNow(), q) {
			if strings.HasPrefix(p.URL, "/lab") {
				t.Errorf("search %q finds %s", q, p.URL)
			}
		}
	}
	files, _ := filepath.Glob("../../web/templates/*.html")
	more, _ := filepath.Glob("../../web/static/js/*.js")
	for _, f := range append(files, more...) {
		base := filepath.Base(f)
		if base == "lab_voice.html" || strings.HasPrefix(base, "lab-voice") {
			continue
		}
		if strings.Contains(readLabFile(t, f), "/lab/") {
			t.Errorf("%s mentions /lab/", base)
		}
	}
}

// The scorer's maths run under node against a golden table, like the camera
// rounding. Missing node fails the test: a skipped check hides drift.
func TestLabVoiceScoreMaths(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node is required for the golden-table check of web/static/js/lab-voice-score.js: %v", err)
	}
	runner := filepath.Join(t.TempDir(), "check.js")
	const js = `const S = require(process.argv[2]);
const t = JSON.parse(require('fs').readFileSync(process.argv[3], 'utf8'));
let bad = 0;
for (const c of t.wer) {
  if (S.errors(c.ref, c.hyp) !== c.errors) { bad++; console.log('errors', JSON.stringify(c)); }
  const w = S.wer(c.ref, c.hyp);
  if (w !== c.wer) { bad++; console.log('wer', JSON.stringify(c), w); }
}
for (const c of t.wake) {
  if (S.wakeHit(c.text, c.word) !== c.hit) { bad++; console.log('wake', JSON.stringify(c)); }
}
if (S.percent(0.2) !== '20%' || S.percent(null) !== '-') { bad++; console.log('percent'); }
console.log(bad === 0 ? 'ok ' + (t.wer.length + t.wake.length) : 'bad ' + bad);
process.exit(bad === 0 ? 0 : 1);
`
	if err := os.WriteFile(runner, []byte(js), 0o600); err != nil {
		t.Fatal(err)
	}
	score, _ := filepath.Abs("../../web/static/js/lab-voice-score.js")
	table, _ := filepath.Abs(filepath.Join("testdata", "lab_voice_score.json"))
	out, err := exec.Command(node, runner, score, table).CombinedOutput()
	if err != nil {
		t.Fatalf("node check failed: %v\n%s", err, out)
	}
	t.Logf("node: %s", out)
}

// Security vet GYST-293 (b): the licence texts shipped with the lab are the
// upstream files byte for byte. Each section runs from the line after BEGIN to
// the newline before END.
func TestVoskLicenceSectionsAreUpstreamVerbatim(t *testing.T) {
	text := readLabFile(t, "../../web/static/licenses/vosk-browser.txt")
	want := map[string]string{
		"COPYING": "bb618af833c817ab01c1564bd3ec75ba4b4f9cf30910a4a2168e30a674ee8cc6",
		"NOTICE":  "31dac6be41950e1c649686f51a1fe1b47c9cdcd993def80bd104f85df2badd5c",
	}
	for name, sum := range want {
		begin := "-----BEGIN " + name + "-----\n"
		end := "\n-----END " + name + "-----"
		i := strings.Index(text, begin)
		if i < 0 {
			t.Fatalf("%s section missing", name)
		}
		rest := text[i+len(begin):]
		j := strings.Index(rest, end)
		if j < 0 {
			t.Fatalf("%s section has no end line", name)
		}
		got := sha256.Sum256([]byte(rest[:j]))
		if hex.EncodeToString(got[:]) != sum {
			t.Errorf("%s section sha256 = %x, want %s", name, got, sum)
		}
	}
	for _, must := range []string{"Vosk-Browser", "Copyright 2020-2022 Ciaran O'Reilly", "Apache License", "vosk-model-small-en-us-0.15", "Apache-2.0"} {
		if !strings.Contains(text, must) {
			t.Errorf("licence file lacks %q", must)
		}
	}
}

// Security vet GYST-293 (c) and plan a6: the pins in git agree with each other
// and with the script and the Dockerfile that enforce them; the repacked model
// is built only by the Go builder image's tooling; every download is HTTPS-only
// and fails on an error status. The binaries are not in git, so their bytes
// are checked here only when a build has put them in place.
func TestVoskPinsAgreeAndDownloadsAreStrict(t *testing.T) {
	const (
		zipSum  = "30f26242c4eb449f948e42cb302dd7a686cb29a3423a8367f99ff41780942498"
		jsSum   = "29504515526e974f4cb053cf08811c4de5fb2a74007c0a5a957db50eaa8d5d0c"
		image   = "golang:1.27.4-bookworm"
		npmSum  = "75ff4cb82862ad418ac4fffee24f2d055ea124e89cf0845d257bfae3e113d147b909d74eccb6483621ce58291aefae600731c958db502a06986a44b415764824"
		commit  = "9408929cf175"
		vendor  = "../../scripts/vosk/vendor.sh"
		pinsDir = "../../web/static/lab/vosk/"
	)
	script := readLabFile(t, vendor)
	prov := readLabFile(t, pinsDir+"PROVENANCE")
	sums := readLabFile(t, pinsDir+"SHA256SUMS")
	arch := readLabFile(t, "../../docs/ARCHITECTURE.md")
	dockerfile := readLabFile(t, "../../Dockerfile")

	// Full model zip hash in the script and PROVENANCE; vosk.js and npm pins in all places.
	for name, src := range map[string]string{"vendor.sh": script, "PROVENANCE": prov} {
		for _, must := range []string{zipSum, jsSum, npmSum, commit} {
			if !strings.Contains(src, must) {
				t.Errorf("%s lacks %s", name, must)
			}
		}
	}
	for _, must := range []string{"0.0.8", commit, jsSum, zipSum} {
		if !strings.Contains(arch, must) {
			t.Errorf("docs/ARCHITECTURE.md lacks %s", must)
		}
	}
	if !strings.Contains(sums, jsSum+"  vosk.js\n") || !regexp.MustCompile(`(?m)^[0-9a-f]{64}  vosk-model-small-en-us-0\.15\.tar\.gz$`).MatchString(sums) {
		t.Errorf("SHA256SUMS does not pin vosk.js and the model tar.gz: %q", sums)
	}

	// The tar.gz pin comes only from the Go builder image's tooling.
	if !strings.Contains(script, `TOOLING_IMAGE="`+image+`"`) {
		t.Errorf("vendor.sh does not name %s as the repack tooling", image)
	}
	if !strings.Contains(script, `fail "the model repack needs the tooling of $TOOLING_IMAGE`) {
		t.Error("vendor.sh does not refuse to repack with other tooling")
	}
	if !strings.Contains(prov, "repack_tooling="+image) {
		t.Errorf("PROVENANCE does not name %s as the repack tooling", image)
	}
	for _, v := range regexp.MustCompile(`(?m)^TOOLING_(?:TAR|GZIP)="(.+)"$`).FindAllStringSubmatch(script, -1) {
		if !strings.Contains(prov, v[1]) {
			t.Errorf("PROVENANCE lacks the tool version %q", v[1])
		}
	}
	gomod := readLabFile(t, "../../go.mod")
	goVersion := regexp.MustCompile(`(?m)^go (\S+)$`).FindStringSubmatch(gomod)
	if goVersion == nil || image != "golang:"+goVersion[1]+"-bookworm" {
		t.Errorf("the repack image %s is not the Go release of go.mod (%v)", image, goVersion)
	}
	if !strings.Contains(dockerfile, "FROM "+image+" AS builder\n") || !strings.Contains(dockerfile, "FROM "+image+" AS vosk\n") {
		t.Error("Dockerfile must keep the builder line and run the vosk stage on the same image")
	}
	if !strings.Contains(dockerfile, "RUN scripts/vosk/vendor.sh --out /out\n") || !strings.Contains(dockerfile, "COPY --from=vosk /out/vosk.js /out/vosk-model-small-en-us-0.15.tar.gz /app/web/static/lab/vosk/\n") {
		t.Error("Dockerfile does not fetch with vendor.sh and copy only its verified output")
	}

	// Every curl is HTTPS-only and fails on an error status.
	curls := 0
	for _, line := range strings.Split(script, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") || !strings.Contains(trim, "curl ") {
			continue
		}
		curls++
		if !strings.Contains(trim, "curl --fail") || !strings.Contains(trim, "--proto '=https'") {
			t.Errorf("vendor.sh download without --fail and --proto '=https': %s", trim)
		}
	}
	if curls == 0 {
		t.Error("vendor.sh has no download to check")
	}
	if strings.Contains(script, "http://") {
		t.Error("vendor.sh names a plain http URL")
	}

	// The binaries stay out of git and out of an unverified image.
	for _, f := range []string{"../../.gitignore", "../../.dockerignore"} {
		src := readLabFile(t, f)
		for _, pat := range []string{"web/static/lab/vosk/vosk.js", "web/static/lab/vosk/*.tar.gz"} {
			if !strings.Contains(src, pat+"\n") {
				t.Errorf("%s lacks %s", filepath.Base(f), pat)
			}
		}
	}
	if out, err := exec.Command("bash", "-n", vendor).CombinedOutput(); err != nil {
		t.Errorf("vendor.sh does not parse: %v\n%s", err, out)
	}

	// When a build has put the files here, they must be the pinned bytes.
	for _, name := range []string{"vosk.js", "vosk-model-small-en-us-0.15.tar.gz"} {
		b, err := os.ReadFile(pinsDir + name)
		if err != nil {
			t.Logf("%s not present (the image build fetches it): bytes not checked", name)
			continue
		}
		sum := sha256.Sum256(b)
		if !strings.Contains(sums, hex.EncodeToString(sum[:])+"  "+name+"\n") {
			t.Errorf("%s does not match SHA256SUMS", name)
		}
	}
}

func readLabFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// GYST-293 user check: the results log held long unbroken lines in a
// white-space: pre block and made the page 652 px wide at 375 px. The log must
// wrap, so the page never scrolls sideways.
func TestLabVoiceResultsLogWrapsLongLines(t *testing.T) {
	page := readLabFile(t, "../../web/templates/lab_voice.html")
	m := regexp.MustCompile(`<pre id="lab-results"[^>]*>`).FindString(page)
	if m == "" {
		t.Fatal("results log element not found")
	}
	for _, want := range []string{"white-space: pre-wrap", "overflow-wrap: anywhere", "max-width: 100%"} {
		if !strings.Contains(m, want) {
			t.Errorf("results log lacks %q: %s", want, m)
		}
	}
}
