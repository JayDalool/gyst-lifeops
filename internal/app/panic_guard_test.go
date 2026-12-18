package app

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"

	"lifeops-tracker/internal/handlers"
)

// GYST-218 c6: the panic guard changes nothing for an answer that does not panic. The same app is built twice,
// once without the guard (A) and once with it (B), and the bytes of a sample of routes are compared.

var requestIDMask = regexp.MustCompile(`\b[0-9a-f]{16}\b`)

func renderAnswer(rec *httptest.ResponseRecorder) string {
	var keys []string
	for k := range rec.Header() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "%d\n", rec.Code)
	for _, k := range keys {
		v := strings.Join(rec.Header()[k], "|")
		if k == "X-Request-Id" {
			v = "<id>"
		}
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	b.WriteString(requestIDMask.ReplaceAllString(rec.Body.String(), "<id>"))
	return b.String()
}

func TestPanicGuardChangesNoAnswerThatDoesNotPanic(t *testing.T) {
	prev := panicGuard
	t.Cleanup(func() { panicGuard = prev })
	// Not parallel: panicGuard is a package variable read by New.
	panicGuard = func(_ *slog.Logger, next http.Handler) http.Handler { return next }
	a := healthzApp(t)
	panicGuard = prev
	b := healthzApp(t)
	routes := []struct{ method, path string }{
		{"GET", "/login"}, {"GET", "/today"}, {"GET", "/nope-404"}, {"POST", "/api/health/sync"},
		{"GET", "/static/css/ui-tokens.css"}, {"GET", "/healthz"}, {"GET", "/manifest.webmanifest"},
		{"GET", "/service-worker.js"}, {"GET", "/favicon.ico"}, {"HEAD", "/healthz"},
	}
	for _, r := range routes {
		got, want := renderAnswer(probe(b, r.method, r.path, nil)), renderAnswer(probe(a, r.method, r.path, nil))
		if got != want {
			t.Errorf("%s %s differs with the guard:\n--- without\n%.400s\n--- with\n%.400s", r.method, r.path, want, got)
		}
		if strings.HasPrefix(want, "500") {
			t.Errorf("%s %s answered 500 in the rig", r.method, r.path)
		}
	}
}

type readFromSpy struct {
	http.ResponseWriter
	readFrom bool
}

func (s *readFromSpy) ReadFrom(r io.Reader) (int64, error) {
	s.readFrom = true
	return io.Copy(io.Discard, r)
}

// ReadFrom must still reach the inner writer, or static files lose sendfile.
func TestPanicGuardKeepsReadFrom(t *testing.T) {
	spy := &readFromSpy{ResponseWriter: httptest.NewRecorder()}
	h := handlers.PanicGuard(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rf, ok := w.(io.ReaderFrom)
		if !ok {
			t.Error("the guard's writer lost ReadFrom")
			return
		}
		_, _ = rf.ReadFrom(strings.NewReader("x"))
	}))
	h.ServeHTTP(spy, httptest.NewRequest("GET", "/", nil))
	if !spy.readFrom {
		t.Fatal("ReadFrom did not reach the inner writer")
	}
}
