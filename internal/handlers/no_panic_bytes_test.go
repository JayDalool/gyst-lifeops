package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// GYST-218 c6: RequestLog with its panic defer must answer every request that does not panic exactly as it
// did before. oldRequestLog is today's middleware, copied unchanged as it stood before the defer was added.
func oldRequestLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set(requestIDHeader, id)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
		rec := &respRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if rec.status < 500 && rec.err == nil {
			return
		}
		attrs := []slog.Attr{
			slog.String("request_id", id),
			slog.String("method", r.Method),
			slog.String("route", routeLabel(r.URL.Path)),
			slog.Int("status", rec.status),
		}
		if rec.err != nil {
			attrs = append(attrs, slog.String("error", cappedError(rec.err)))
		}
		logger.LogAttrs(r.Context(), slog.LevelError, "request failed", attrs...)
	})
}

var hexID = regexp.MustCompile(`\b[0-9a-f]{16}\b`)

func answerBytes(w *httptest.ResponseRecorder) string {
	var keys []string
	for k := range w.Header() {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "%d\n", w.Code)
	for _, k := range keys {
		v := strings.Join(w.Header()[k], "|")
		if k == requestIDHeader {
			v = "<id>"
		}
		fmt.Fprintf(&b, "%s: %s\n", k, v)
	}
	b.WriteString(hexID.ReplaceAllString(w.Body.String(), "<id>"))
	return b.String()
}

func TestRequestLogPanicDeferChangesNoNormalAnswer(t *testing.T) {
	rig := newLogRig(t)
	cookie := rig.signIn(t)
	oldH := oldRequestLog(rig.h.Logger, rig.h.Authenticated())
	paths := []string{"/today", "/tasks", "/health", "/more", "/nope-404", "/tasks/999999", "/api/nope", "/login", "/calendar", "/settings"}
	for _, p := range paths {
		for _, accept := range []string{"text/html", "*/*"} {
			get := func(h http.Handler) string {
				r := httptest.NewRequest(http.MethodGet, p, nil)
				r.Header.Set("Accept", accept)
				r.AddCookie(cookie)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return answerBytes(w)
			}
			if want, got := get(oldH), get(rig.server); want != got {
				t.Errorf("GET %s (%s) differs:\n--- before\n%.300s\n--- after\n%.300s", p, accept, want, got)
			}
		}
	}
}
