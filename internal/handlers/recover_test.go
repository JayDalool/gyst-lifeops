package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// GYST-218: a panic answers 500 with the normal error text and reference, logs the panic's type, code place,
// route label and reference only, and never lets request or panic text reach a log, page or header.
// Every value is a planted fake string.

const panicMarker = "PLANTED-MARKER-7c2e"

type markerStringer struct{}

func (markerStringer) String() string { return panicMarker }

type markerFields struct{ Note string }

// panicValue panics with the named kind of value, each holding the marker.
func panicValue(kind string) {
	switch kind {
	case "error":
		panic(errors.New(panicMarker))
	case "stringer":
		panic(markerStringer{})
	case "struct":
		panic(markerFields{Note: panicMarker})
	}
	panic(panicMarker)
}

// syncBuf is a bytes.Buffer the server's goroutine can write while the test reads: the race detector sees no
// ordering across a network connection, so the test and the handler must not share a bare buffer.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
func (s *syncBuf) Len() int                    { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Len() }

type panicRig struct {
	srv    *httptest.Server
	logBuf *syncBuf
	errBuf *syncBuf // net/http's own ErrorLog: must stay empty
}

// newPanicRig serves handler under RequestLog and PanicGuard the way the app wires them: the guard outside,
// RequestLog inside for the routes it wraps.
func newPanicRig(t *testing.T, inner http.Handler, guarded bool) *panicRig {
	t.Helper()
	rig := &panicRig{logBuf: &syncBuf{}, errBuf: &syncBuf{}}
	logger := slog.New(slog.NewJSONHandler(rig.logBuf, nil))
	var h http.Handler = http.NewServeMux()
	mux := http.NewServeMux()
	mux.Handle("/static/", inner) // outside RequestLog, like the app
	mux.Handle("/", RequestLog(logger, inner))
	h = mux
	if guarded {
		h = PanicGuard(logger, mux)
	}
	rig.srv = httptest.NewUnstartedServer(h)
	rig.srv.Config.ErrorLog = log.New(rig.errBuf, "", 0)
	rig.srv.Start()
	t.Cleanup(rig.srv.Close)
	return rig
}

func (rig *panicRig) get(t *testing.T, method, path string, mutate func(*http.Request)) (*http.Response, string, error) {
	t.Helper()
	req, err := http.NewRequest(method, rig.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/html")
	if mutate != nil {
		mutate(req)
	}
	resp, err := rig.srv.Client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp, string(body), err
}

func (rig *panicRig) lines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(rig.logBuf.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", l)
		}
		out = append(out, m)
	}
	return out
}

// panicHandler dispatches on the path. Page views are flagged the way Authenticated() flags them.
func panicHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := r.Header.Get("X-Kind")
		p := strings.TrimPrefix(r.URL.Path, "/static") // the same cases serve the unwrapped routes
		switch {
		case strings.HasPrefix(p, "/ok"):
			fmt.Fprint(w, "fine")
		case strings.HasPrefix(p, "/boom-page"):
			markPageView(w, r, normalizePath(r.URL.Path))
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-noted"):
			markPageView(w, r, normalizePath(r.URL.Path))
			noteError(w, errors.New(panicMarker))
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-write"):
			markPageView(w, r, normalizePath(r.URL.Path))
			writeError(httptest.NewRecorder(), 500, "x", errors.New(panicMarker)) // a recorder: noted by no one
			noteError(w, errors.New(panicMarker))
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-headers"):
			w.Header().Set("Location", "/x?q="+panicMarker)
			w.Header().Set("Content-Disposition", "attachment; filename="+panicMarker)
			w.Header().Set(requestIDHeader, panicMarker)
			http.SetCookie(w, &http.Cookie{Name: "gyst_session", Value: "fake-added-cookie"})
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-late"):
			fmt.Fprint(w, "partial")
			_ = http.NewResponseController(w).Flush()
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-flush"):
			// Flush before any Write: the 200 header is already on the wire.
			_ = http.NewResponseController(w).Flush()
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-103-201"):
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusCreated)
			_ = http.NewResponseController(w).Flush() // send the 201 so the client sees it before the cut
			panicValue(kind)
		case strings.HasPrefix(p, "/boom-103"):
			markPageView(w, r, normalizePath(r.URL.Path))
			w.WriteHeader(http.StatusEarlyHints) // interim: not the answer
			panicValue(kind)
		case strings.HasPrefix(p, "/abort-early"):
			panic(http.ErrAbortHandler)
		case strings.HasPrefix(p, "/abort-late"):
			fmt.Fprint(w, "partial")
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		case strings.HasPrefix(p, "/goexit"):
			runtime.Goexit()
		default: // /boom, /static/boom, /api/boom
			panicValue(kind)
		}
	})
}

func TestPanicPageViewAnswers500PageAndServerKeepsRunning(t *testing.T) {
	rig := newPanicRig(t, panicHandler(), true)
	resp, body, err := rig.get(t, http.MethodGet, "/boom-page", nil)
	if err != nil || resp.StatusCode != 500 {
		t.Fatalf("status %v err %v", resp, err)
	}
	ref := resp.Header.Get(requestIDHeader)
	if ref == "" || !strings.Contains(body, ref) || !strings.Contains(body, "Try again") {
		t.Fatalf("not the styled 500 page with the reference: %q", body)
	}
	if resp2, body2, err := rig.get(t, http.MethodGet, "/ok", nil); err != nil || resp2.StatusCode != 200 || body2 != "fine" {
		t.Fatalf("server did not keep running: %v %v %q", resp2, err, body2)
	}
}

func TestPanicFetchAndAPIAnswerPlainText(t *testing.T) {
	rig := newPanicRig(t, panicHandler(), true)
	for _, path := range []string{"/boom", "/api/boom", "/static/boom"} {
		resp, body, err := rig.get(t, http.MethodGet, path, func(r *http.Request) { r.Header.Set("Accept", "*/*") })
		if err != nil || resp.StatusCode != 500 {
			t.Fatalf("%s: %v %v", path, resp, err)
		}
		want := "Something went wrong. Reference: " + resp.Header.Get(requestIDHeader) + ".\n"
		if resp.Header.Get(requestIDHeader) == "" || body != want {
			t.Fatalf("%s: body %q, want %q", path, body, want)
		}
	}
}

func TestPanicPostPageViewAnswersGoBackPage(t *testing.T) {
	rig := newPanicRig(t, panicHandler(), true)
	resp, body, err := rig.get(t, http.MethodPost, "/boom-page", nil)
	if err != nil || resp.StatusCode != 500 || !strings.Contains(body, "Go back") {
		t.Fatalf("%v %v %q", resp, err, body)
	}
}

func TestPanicGuardKeepsSecurityHeadersOnStaticRoute(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	h := SecurityHeaders(PanicGuard(logger, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(panicMarker) })))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/static/x.css", nil))
	if w.Code != 500 || w.Header().Get("X-Frame-Options") == "" || w.Header().Get(requestIDHeader) == "" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestPanicLogLineHoldsTypeAtRouteReferenceOnly(t *testing.T) {
	rig := newPanicRig(t, panicHandler(), true)
	resp, _, _ := rig.get(t, http.MethodGet, "/boom-noted/12", func(r *http.Request) { r.Header.Set("X-Kind", "error") })
	lines := rig.lines(t)
	if len(lines) != 1 {
		t.Fatalf("%d log lines: %s", len(lines), rig.logBuf.String())
	}
	l := lines[0]
	want := map[string]any{"msg": "request failed", "level": "ERROR", "request_id": resp.Header.Get(requestIDHeader),
		"method": "GET", "route": "/boom-noted/:id", "status": float64(500), "panic_type": "*errors.errorString"}
	for k, v := range want {
		if l[k] != v {
			t.Fatalf("%s = %v, want %v", k, l[k], v)
		}
	}
	if at, _ := l["panic_at"].(string); !regexp.MustCompile(`^\S+ recover_test\.go:\d+$`).MatchString(at) {
		t.Fatalf("panic_at = %q", at)
	}
	if _, has := l["error"]; has {
		t.Fatal("an error key is logged")
	}
	if rig.errBuf.Len() != 0 {
		t.Fatalf("net/http ErrorLog holds: %q", rig.errBuf.String())
	}
}

// The /static/ path is outside RequestLog, so it exercises the outer guard's own after-the-answer branch.
func TestPanicAfterAnswerStartedClosesConnectionAndLogsOnce(t *testing.T) {
	for _, path := range []string{"/boom-late", "/static/boom-late", "/boom-flush", "/boom-103-201"} {
		t.Run(path, func(t *testing.T) { panicAfterAnswerStarted(t, path) })
	}
}

func panicAfterAnswerStarted(t *testing.T, path string) {
	rig := newPanicRig(t, panicHandler(), true)
	req, _ := http.NewRequest("GET", rig.srv.URL+path, nil)
	resp, err := rig.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	wantBody := "partial"
	if path == "/boom-flush" {
		wantBody = "" // nothing was written before the panic
	}
	wantCode := 200
	if path == "/boom-103-201" {
		wantCode, wantBody = 201, ""
	}
	if resp.StatusCode != wantCode || string(body) != wantBody || readErr == nil {
		t.Fatalf("status %d body %q readErr %v: want 200, cut body, closed connection", resp.StatusCode, body, readErr)
	}
	// The client can see the cut before the server goroutine has finished its log call; wait for the line.
	for i := 0; i < 200 && rig.logBuf.Len() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	lines := rig.lines(t)
	if len(lines) != 1 {
		t.Fatalf("%d log lines: %s", len(lines), rig.logBuf.String())
	}
	l := lines[0]
	// Each field by name. On a route behind RequestLog the id is the one the client got; on the outer guard's
	// route the header was already sent, so the guard's own id is only in the log.
	if id, _ := l["request_id"].(string); !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(id) ||
		(path != "/static/boom-late" && id != resp.Header.Get(requestIDHeader)) {
		t.Errorf("request_id = %v", l["request_id"])
	}
	wantStatus := float64(200)
	if path == "/boom-103-201" {
		wantStatus = 201
	}
	for k, want := range map[string]any{"msg": "request failed", "method": "GET", "route": path, "status": wantStatus,
		"aborted": true, "panic_type": "string"} {
		if l[k] != want {
			t.Errorf("%s = %v, want %v", k, l[k], want)
		}
	}
	if at, _ := l["panic_at"].(string); !regexp.MustCompile(`^\S+ recover_test\.go:\d+$`).MatchString(at) {
		t.Errorf("panic_at = %q", at)
	}
	if strings.Contains(rig.logBuf.String(), panicMarker) {
		t.Errorf("the planted marker reached the log: %s", rig.logBuf.String())
	}
	if rig.errBuf.Len() != 0 {
		t.Fatalf("ErrorLog: %q", rig.errBuf.String())
	}
}

func TestErrAbortHandlerKeepsItsMeaning(t *testing.T) {
	for _, path := range []string{"/abort-early", "/abort-late", "/static/abort-early"} {
		rig := newPanicRig(t, panicHandler(), true)
		_, _, err := rig.get(t, http.MethodGet, path, nil)
		if err == nil {
			t.Fatalf("%s: connection was not closed", path)
		}
		if rig.logBuf.Len() != 0 || rig.errBuf.Len() != 0 {
			t.Fatalf("%s logged: %q %q", path, rig.logBuf.String(), rig.errBuf.String())
		}
	}
}

func TestGoexitPassesThroughUnchanged(t *testing.T) {
	rig := newPanicRig(t, panicHandler(), true)
	resp, _, err := rig.get(t, http.MethodGet, "/goexit", nil)
	if err == nil && resp.StatusCode == 500 {
		t.Fatal("Goexit was turned into a 500")
	}
	if rig.logBuf.Len() != 0 {
		t.Fatalf("Goexit logged: %q", rig.logBuf.String())
	}
}

// leaks names the places that hold the marker; the same scan finds a planted leak (self-check below).
func leaks(parts map[string]string) []string {
	var out []string
	for name, text := range parts {
		if strings.Contains(text, panicMarker) {
			out = append(out, name)
		}
	}
	return out
}

func TestPanicScanFindsAPlantedLeak(t *testing.T) {
	for _, name := range []string{"log", "body", "headers"} {
		parts := map[string]string{"log": "ok", "body": "ok", "headers": "ok"}
		parts[name] = "x " + panicMarker + " y"
		if got := leaks(parts); len(got) != 1 || got[0] != name {
			t.Fatalf("planted leak in %s: found %v", name, got)
		}
	}
}

// hrefExceptions removes the Try again and Go back links: the path may stay there (Jay's answer 469).
var hrefExceptions = regexp.MustCompile(`<a class="gyst-state-btn[^"]*" href="[^"]*">`)

func TestPanicMarkerReachesNoLogPageOrHeader(t *testing.T) {
	for _, path := range []string{"/boom-page", "/boom-noted", "/boom-write", "/boom", "/static/boom"} {
		for _, kind := range []string{"string", "error", "stringer", "struct"} {
			rig := newPanicRig(t, panicHandler(), true)
			resp, body, err := rig.get(t, http.MethodPost, path+"?q="+panicMarker, func(r *http.Request) {
				r.Header.Set("X-Kind", kind)
				r.Header.Set("X-Custom", panicMarker)
				r.Header.Set("Referer", r.URL.Scheme+"://"+r.URL.Host+"/ok?r="+panicMarker)
				r.AddCookie(&http.Cookie{Name: "other", Value: panicMarker})
				r.Body = io.NopCloser(strings.NewReader(url.Values{"f": {panicMarker}}.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			})
			if err != nil || resp.StatusCode != 500 {
				t.Fatalf("%s %s: %v %v", path, kind, resp, err)
			}
			if got := leaks(map[string]string{"log": rig.logBuf.String(), "errlog": rig.errBuf.String(),
				"body": body, "headers": fmt.Sprint(resp.Header)}); len(got) != 0 {
				t.Fatalf("%s %s: marker in %v\n%s\n%s", path, kind, got, rig.logBuf.String(), body)
			}
		}
	}
}

func TestPanicMarkerExceptionsAreOnlyPathInLinksAndRouteLabel(t *testing.T) {
	// (a) a path segment routeLabel maps to :param, and the Referer path: only in the two links, query dropped.
	rig := newPanicRig(t, panicHandler(), true)
	resp, body, err := rig.get(t, http.MethodPost, "/boom-page/"+panicMarker+"?q=SECRET-QUERY", func(r *http.Request) {
		r.Header.Set("X-Kind", "string")
		r.Header.Set("Referer", "http://"+r.URL.Host+"/back/"+panicMarker+"?r=SECRET-REFERER-QUERY")
	})
	if err != nil || resp.StatusCode != 500 {
		t.Fatalf("%v %v", resp, err)
	}
	if !strings.Contains(body, `href="/back/`+panicMarker+`"`) { // a POST page offers Go back
		t.Fatalf("Go back does not keep the path without the query: %s", body)
	}
	_, getBody, _ := rig.get(t, http.MethodGet, "/boom-page/"+panicMarker+"?q=SECRET-QUERY", func(r *http.Request) { r.Header.Set("X-Kind", "string") })
	if !strings.Contains(getBody, `href="/boom-page/`+panicMarker+`"`) || strings.Contains(getBody, "SECRET-") {
		t.Fatalf("Try again does not keep the path without the query: %s", getBody)
	}
	rest := hrefExceptions.ReplaceAllString(body, "")
	if got := leaks(map[string]string{"page": rest, "log": rig.logBuf.String(), "headers": fmt.Sprint(resp.Header)}); len(got) != 0 {
		t.Fatalf("marker outside the link exception: %v", got)
	}
	if strings.Contains(body+rig.logBuf.String(), "SECRET-") {
		t.Fatal("a query reached the page or log")
	}
	// the fetch text answer holds it nowhere
	_, text, _ := rig.get(t, http.MethodGet, "/boom/"+panicMarker, func(r *http.Request) { r.Header.Set("Accept", "*/*") })
	if strings.Contains(text, panicMarker) {
		t.Fatalf("fetch text holds the marker: %q", text)
	}
	// (b) a short lowercase marker segment shows only in the log's route field, as on every request today.
	rig = newPanicRig(t, panicHandler(), true)
	_, text, _ = rig.get(t, http.MethodGet, "/boom/lowmark", func(r *http.Request) { r.Header.Set("Accept", "*/*") })
	lines := rig.lines(t)
	if len(lines) != 1 || lines[0]["route"] != "/boom/lowmark" || strings.Contains(text, "lowmark") {
		t.Fatalf("route label %v, body %q", lines, text)
	}
}

func TestPanicUndoesHeadersTheHandlerSetButKeepsAddedCookies(t *testing.T) {
	for _, guarded := range []string{"/boom-headers", "/static/boom-headers"} {
		rig := newPanicRig(t, panicHandler(), true)
		resp, _, err := rig.get(t, http.MethodGet, guarded, func(r *http.Request) { r.Header.Set("X-Kind", "string"); r.Header.Set("Accept", "*/*") })
		if err != nil || resp.StatusCode != 500 {
			t.Fatalf("%v %v", resp, err)
		}
		if resp.Header.Get("Location") != "" || resp.Header.Get("Content-Disposition") != "" {
			t.Fatalf("%s: handler headers survived: %v", guarded, resp.Header)
		}
		if id := resp.Header.Get(requestIDHeader); id == "" || id == panicMarker {
			t.Fatalf("%s: X-Request-Id = %q", guarded, id)
		}
		if len(resp.Cookies()) != 1 {
			t.Fatalf("added cookie lost: %v", resp.Cookies())
		}
	}
}

// GYST-218: a 103 Early Hints is interim, so a panic after it still gets the normal 500 page.
func TestPanicAfterInterimStatusStillAnswers500(t *testing.T) {
	rig := newPanicRig(t, panicHandler(), true)
	resp, body, err := rig.get(t, http.MethodGet, "/boom-103", nil)
	if err != nil || resp.StatusCode != 500 || !strings.Contains(body, resp.Header.Get(requestIDHeader)) {
		t.Fatalf("%v %v %q", resp, err, body)
	}
	lines := rig.lines(t)
	if len(lines) != 1 || lines[0]["status"] != float64(500) || lines[0]["aborted"] != nil {
		t.Fatalf("log: %s", rig.logBuf.String())
	}
}
