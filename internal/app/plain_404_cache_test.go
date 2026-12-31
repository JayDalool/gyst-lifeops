package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestPlain404CachePolicyThroughMux(t *testing.T) {
	a := healthzApp(t)
	cookie := signInThroughMux(t, a.Handler)
	server := httptest.NewServer(a.Handler)
	defer server.Close()
	client := server.Client()

	for _, route := range []struct {
		path, body, cache string
		getOnly, guest    bool
	}{
		{"/no-such-page", "404 page not found\n", "no-store", false, false},
		{"/projects/999999", "not found\n", "no-store", true, false},
		{"/api/no-such", "404 page not found\n", "no-store", false, false},
		{"/calendar/feed/fictional-invalid.ics", "404 page not found\n", "no-store", true, true},
		{"/static/fictional-missing.js", "404 page not found\n", "", false, true},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(method+" "+route.path, func(t *testing.T) {
				req, err := http.NewRequest(method, server.URL+route.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !route.guest {
					req.AddCookie(cookie)
				}
				req.Header.Set("Accept", "*/*")
				req.Header.Set("Sec-Fetch-Mode", "cors")
				req.Header.Set("Sec-Fetch-Dest", "empty")
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				wantStatus, wantBody, wantCache := http.StatusNotFound, route.body, route.cache
				if method == http.MethodHead && route.getOnly {
					// GYST-208: the refusal is a private answer too, so it carries no-store.
					// The anonymous feed is on the public list, but since GYST-220 (c6)
					// SecurityHeaders makes every feed answer no-store, its 405 included.
					wantStatus, wantBody, wantCache = http.StatusMethodNotAllowed, "method not allowed\n", "no-store"
				}
				wantLength := len(wantBody)
				if method == http.MethodHead {
					wantBody = ""
				}
				if resp.StatusCode != wantStatus || string(body) != wantBody {
					t.Errorf("response = %d %q, want %d %q", resp.StatusCode, body, wantStatus, wantBody)
				}
				if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
					t.Errorf("Content-Type = %q", got)
				}
				if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(wantLength) {
					t.Errorf("Content-Length = %q, want %d", got, wantLength)
				}
				if got := strings.Join(resp.Header.Values("Cache-Control"), ","); got != wantCache {
					t.Errorf("Cache-Control = %q, want %q", got, wantCache)
				}
				for _, name := range []string{"Vary", "ETag", "Last-Modified"} {
					if got := resp.Header.Get(name); got != "" {
						t.Errorf("%s = %q, want no header", name, got)
					}
				}
			})
		}
	}
}
