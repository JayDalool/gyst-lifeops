package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func noStoreCount(h http.Header) int {
	n := 0
	for _, v := range h.Values("Cache-Control") {
		if v == "no-store" {
			n++
		}
	}
	return n
}

// GYST-208: the public list is exact. Every near miss is private.
func TestPublicResponseList(t *testing.T) {
	cases := []struct {
		method, target string
		public         bool
	}{
		{"GET", "/static/css/styles.css", true},
		{"HEAD", "/static/js/app.js?v=1", true},
		{"GET", "/manifest.webmanifest", true},
		{"GET", "/service-worker.js", true},
		{"GET", "/favicon.ico", true},
		{"GET", "/calendar/feed/fictional-token.ics", true},
		{"GET", "/calendar/feed/fictional-token/courses.ics", true},
		{"POST", "/static/css/styles.css", false},
		{"OPTIONS", "/favicon.ico", false},
		{"GET", "/static/", false},
		{"GET", "/static", false},
		{"GET", "/static%2Ftasks", false},
		{"GET", "/static/%2e%2e/tasks", false},
		{"GET", "/static/../tasks", false},
		{"GET", "/static//x", false},
		{"GET", "/calendar%2Ffeed/x", false},
		{"GET", "/calendar/feed/", false},
		{"GET", "/calendar/feed", false},
		{"GET", "/calendar.ics", false},
		{"GET", "/courses/calendar.ics", false},
		{"GET", "/Static/css/styles.css", false},
		{"GET", "/favicon.ico/", false},
		{"GET", "/today", false},
		{"GET", "/healthz", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, c.target, nil)
		if got := publicResponse(r); got != c.public {
			t.Errorf("%s %s: public = %v, want %v", c.method, c.target, got, c.public)
		}
	}
}

func serveThrough(h http.HandlerFunc, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	PrivateResponses(h).ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func TestPrivateResponsesHeaderRules(t *testing.T) {
	t.Run("handler deletes it and writes nothing", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) { w.Header().Del("Cache-Control") }, "GET", "/today")
		if noStoreCount(rec.Header()) != 1 || len(rec.Header().Values("Cache-Control")) != 1 {
			t.Errorf("Cache-Control = %v", rec.Header().Values("Cache-Control"))
		}
	})
	t.Run("handler sets its own value before writing", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=60")
			w.Write([]byte("x"))
		}, "GET", "/today")
		if got := rec.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
			t.Errorf("Cache-Control = %v", got)
		}
	})
	t.Run("handler appends a second value", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Add("Cache-Control", "no-store")
			w.WriteHeader(http.StatusCreated)
		}, "POST", "/tasks")
		if got := rec.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" || rec.Code != 201 {
			t.Errorf("Cache-Control = %v code %d", got, rec.Code)
		}
	})
	t.Run("error, redirect, download and plain 404 keep it", func(t *testing.T) {
		for name, fn := range map[string]http.HandlerFunc{
			"404":      func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
			"500":      func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) },
			"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", http.StatusSeeOther) },
			"download": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Disposition", `attachment; filename="x.ics"`)
				w.Write([]byte("BEGIN"))
			},
		} {
			rec := serveThrough(fn, "GET", "/anything")
			if got := rec.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
				t.Errorf("%s: Cache-Control = %v", name, got)
			}
		}
	})
	t.Run("informational response is passed through, then the final one is private", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Del("Cache-Control")
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Cache-Control")
			w.WriteHeader(http.StatusOK)
		}, "GET", "/today")
		if noStoreCount(rec.Header()) != 1 { // the recorder keeps the first code it sees, so only the header is judged here
			t.Errorf("code %d, %v", rec.Code, rec.Header())
		}
	})
	t.Run("flush before write", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Del("Cache-Control")
			w.(http.Flusher).Flush()
		}, "GET", "/today")
		if noStoreCount(rec.Header()) != 1 {
			t.Errorf("%v", rec.Header())
		}
	})
	t.Run("response controller reaches the real writer", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("Flush: %v", err)
			}
		}, "GET", "/today")
		if noStoreCount(rec.Header()) != 1 || !rec.Flushed {
			t.Errorf("%v flushed=%v", rec.Header(), rec.Flushed)
		}
	})
	t.Run("public answers keep their own header", func(t *testing.T) {
		rec := serveThrough(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Write([]byte("x"))
		}, "GET", "/favicon.ico")
		if got := strings.Join(rec.Header().Values("Cache-Control"), ","); got != "public, max-age=86400" {
			t.Errorf("Cache-Control = %q", got)
		}
		rec = serveThrough(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) }, "GET", "/static/a.js")
		if len(rec.Header().Values("Cache-Control")) != 0 {
			t.Errorf("static got %v", rec.Header().Values("Cache-Control"))
		}
	})
}
