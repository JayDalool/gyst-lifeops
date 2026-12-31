package app

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

func TestSecurityHeadersThroughAppHandler(t *testing.T) {
	a := healthzApp(t)
	cases := []struct{ method, path string }{
		{"GET", "/login"},
		{"GET", "/static/css/styles.css"},
		{"GET", "/service-worker.js"},
		{"GET", "/manifest.webmanifest"},
		{"GET", "/favicon.ico"},
		{"GET", "/healthz"},
		{"POST", "/api/health/sync"},
		{"GET", "/today"},    // redirect to /login when signed out
		{"GET", "/nope-404"}, // falls through to the session middleware
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		a.Handler.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		h := rec.Header()
		if !strings.Contains(h.Get("Content-Security-Policy-Report-Only"), "frame-ancestors 'none'") {
			t.Errorf("%s %s: missing CSP", c.method, c.path)
		}
		if h.Get("X-Frame-Options") != "DENY" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "same-origin" || h.Get("Permissions-Policy") == "" {
			t.Errorf("%s %s: missing headers: %v", c.method, c.path, h)
		}
	}
}

// GYST-169, 13B DD-15: the icon sprite is a file of this site (img-src 'self' covers it) and is
// served as SVG, with the same headers as every other static file.
func TestIconSpriteIsServedSameOrigin(t *testing.T) {
	a := healthzApp(t)
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/static/icons.svg?v=r7-7", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /static/icons.svg = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("Content-Type = %q, want image/svg+xml", ct)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("sprite served without nosniff")
	}
	if !strings.Contains(rec.Body.String(), `<symbol id="i-home" viewBox="0 0 24 24">`) {
		t.Error("sprite body is not the icon sprite")
	}
}

// GYST-220 c6, on the final response through a.Handler: every feed answer is
// no-referrer and no-store, whatever its status; Settings and its feed form
// keep same-origin (a no-referrer page makes its forms post Origin: null,
// which the same-origin guard refuses) and are no-store. The forced 500 uses
// the app's own database handle (a.DB) to drop a table the feed reads after
// the token check.
func TestCalendarFeedHeadersThroughAppHandler(t *testing.T) {
	a := healthzApp(t)
	token, _, err := a.service.GenerateCalendarToken(context.Background(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: "session:test", Ingress: services.AuditIngressTailnet, TargetRef: "settings:calendar_feed",
	})
	if err != nil {
		t.Fatal(err)
	}
	cookie := signInThroughMux(t, a.Handler)
	do := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		var body *strings.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		} else {
			body = strings.NewReader("")
		}
		req := httptest.NewRequest(method, path, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", "https://example.com")
		}
		if strings.HasPrefix(path, "/settings") {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		a.Handler.ServeHTTP(rec, req)
		return rec
	}
	type want struct {
		code     int
		referrer string
	}
	check := func(name string, rec *httptest.ResponseRecorder, w want) {
		t.Helper()
		if rec.Code != w.code {
			t.Errorf("%s: status %d, want %d", name, rec.Code, w.code)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != w.referrer {
			t.Errorf("%s: Referrer-Policy %q, want %q", name, got, w.referrer)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", name, got)
		}
		if strings.Contains(rec.Header().Get("Location"), token) {
			t.Errorf("%s: Location holds the token", name)
		}
	}
	check("feed 200", do("GET", "/calendar/feed/"+token+".ics", nil), want{200, "no-referrer"})
	check("feed 404 token", do("GET", "/calendar/feed/"+strings.Repeat("2", 64)+".ics", nil), want{404, "no-referrer"})
	check("feed 404 scope", do("GET", "/calendar/feed/"+token+"/other.ics", nil), want{404, "no-referrer"})
	check("feed 405", do("POST", "/calendar/feed/"+token+".ics", nil), want{405, "no-referrer"})
	check("GET /settings", do("GET", "/settings", nil), want{200, "same-origin"})
	reveal := do("POST", "/settings/calendar-token", url.Values{"action": {"generate"}, "password": {appTestPassword}})
	check("reveal", reveal, want{200, "same-origin"})
	if !strings.Contains(reveal.Body.String(), "https://example.com/calendar/feed/") {
		t.Error("the reveal holds no link")
	}
	check("revoke", do("POST", "/settings/calendar-token", url.Values{"action": {"revoke"}, "password": {appTestPassword}}), want{303, "same-origin"})
	// Last of the form posts: a failure delays the next attempt (login throttle).
	check("wrong password", do("POST", "/settings/calendar-token", url.Values{"action": {"generate"}, "password": {"wrong"}}), want{401, "same-origin"})

	token, _, err = a.service.GenerateCalendarToken(context.Background(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: "session:test", Ingress: services.AuditIngressTailnet, TargetRef: "settings:calendar_feed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(`DROP TABLE learning_blocks`); err != nil {
		t.Fatal(err)
	}
	check("feed 500", do("GET", "/calendar/feed/"+token+"/courses.ics", nil), want{500, "no-referrer"})
	for _, path := range []string{"/login", "/today"} {
		if rp := do("GET", path, nil).Header().Get("Referrer-Policy"); rp != "same-origin" {
			t.Errorf("%s: Referrer-Policy %q", path, rp)
		}
	}
}
