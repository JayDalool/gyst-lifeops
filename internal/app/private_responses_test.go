package app

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// GYST-208 route walk through the whole app. Each route family is hit signed out and signed in, with the methods it
// answers and some it refuses. Everything is no-store except the public list, which keeps today's header.
func TestNoStoreRouteWalk(t *testing.T) {
	a := healthzApp(t)
	cookie := signInThroughMux(t, a.Handler)
	server := httptest.NewServer(a.Handler)
	defer server.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	private := []string{
		"/", "/today", "/login", "/logout", "/tasks", "/tasks/1", "/projects", "/projects/999999", "/galaxy", "/health", "/health/nutrition",
		"/health/plan", "/courses", "/courses/calendar.ics", "/calendar.ics", "/calendar/projects.ics", "/roadmap/export", "/roadmaps",
		"/search?q=a", "/more", "/settings", "/api/health", "/api/health/sync", "/api/automation/events", "/api/no-such", "/no-such-page",
		"/healthz", "/healthz/", "/static", "/static/", "/calendar/feed", "/calendar/feed/", "/Static/css/styles.css",
		"/static%2Ftasks", "/static/%2e%2e/tasks", "/calendar%2Ffeed/x",
	}
	public := []string{
		"/static/css/styles.css", "/static/fictional-missing.js", "/manifest.webmanifest", "/service-worker.js", "/favicon.ico",
		"/calendar/feed/fictional-invalid.ics",
	}
	for _, signedIn := range []bool{false, true} {
		for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "OPTIONS"} {
			for _, path := range private {
				req, _ := http.NewRequest(method, server.URL+path, nil)
				if signedIn {
					req.AddCookie(cookie)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("%s %s: %v", method, path, err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if got := resp.Header.Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
					t.Errorf("signedIn=%v %s %s: Cache-Control = %v (status %d)", signedIn, method, path, got, resp.StatusCode)
				}
			}
		}
	}
	want := map[string]string{
		"/service-worker.js": "no-cache", "/favicon.ico": "public, max-age=86400",
	}
	for _, path := range public {
		req, _ := http.NewRequest("GET", server.URL+path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		got := strings.Join(resp.Header.Values("Cache-Control"), ",")
		if path == "/calendar/feed/fictional-invalid.ics" || path == "/static/fictional-missing.js" {
			// An unknown token or file is a 404 the handler answers itself; the static 404 has none, the feed 404 is private today.
			continue
		}
		if got != want[path] {
			t.Errorf("%s: Cache-Control = %q, want %q", path, got, want[path])
		}
	}
}

// Raw spellings the client library would clean up are sent over a socket, as is CONNECT.
func TestNoStoreRawRequestLines(t *testing.T) {
	a := healthzApp(t)
	server := httptest.NewServer(a.Handler)
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")
	for _, line := range []string{
		"GET /static%2Ftasks HTTP/1.1", "GET /static/%2e%2e/tasks HTTP/1.1", "GET /calendar%2Ffeed/x HTTP/1.1",
		"GET /static/../tasks HTTP/1.1", "GET //today HTTP/1.1", "CONNECT example.invalid:443 HTTP/1.1",
	} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(conn, line+"\r\nHost: "+addr+"\r\nConnection: close\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			conn.Close()
			t.Fatalf("%s: %v", line, err)
		}
		if got := resp.Header.Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
			t.Errorf("%s: Cache-Control = %v (status %d)", line, got, resp.StatusCode)
		}
		resp.Body.Close()
		conn.Close()
	}
}
