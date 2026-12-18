package handlers

import (
	"bufio"
	"net"
	"net/http"
	"strings"
)

// GYST-208: every answer is private (Cache-Control: no-store) unless it is on the short public list below.
// The list is matched on the canonical escaped path and the method; a spelling that is not exactly canonical
// (percent escapes, dot segments, doubled slashes, backslashes, other methods) is private, so a near miss can
// only ever gain the header, never lose it.

// publicResponse reports whether a request is for one of the answers that anyone may open without signing in
// and that keep their own caching header: static files, the manifest, the favicon, the service worker file and
// the tokenized calendar feed. Sign-in-required exports and the plain calendar files are not on it (Jay's answer 419).
func publicResponse(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.EscapedPath()
	if p == "" || p[0] != '/' || strings.ContainsAny(p, "%\\") || strings.Contains(p, "//") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	switch p {
	case "/manifest.webmanifest", "/service-worker.js", "/favicon.ico":
		return true
	}
	if rest, ok := strings.CutPrefix(p, "/static/"); ok {
		return rest != ""
	}
	if rest, ok := strings.CutPrefix(p, "/calendar/feed/"); ok {
		return rest != ""
	}
	return false
}

// PrivateResponses marks every response that is not on the public list as no-store. The header is set again at
// the first final write or flush, and after a handler that wrote nothing, so a handler that deleted or replaced
// it cannot lose it. Status, body, cookies, redirects and informational responses are untouched.
func PrivateResponses(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if publicResponse(r) {
			next.ServeHTTP(w, r)
			return
		}
		pw := &privateWriter{ResponseWriter: w}
		pw.apply()
		next.ServeHTTP(pw, r)
		if !pw.final {
			pw.apply()
		}
	})
}

type privateWriter struct {
	http.ResponseWriter
	final bool
}

func (p *privateWriter) apply() {
	p.Header().Set("Cache-Control", "no-store")
}

func (p *privateWriter) WriteHeader(code int) {
	// 1xx (except 101) can repeat and are not the answer; the header is kept as it is.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		p.ResponseWriter.WriteHeader(code)
		return
	}
	if !p.final {
		p.final = true
		p.apply()
	}
	p.ResponseWriter.WriteHeader(code)
}

func (p *privateWriter) Write(b []byte) (int, error) {
	if !p.final {
		p.final = true
		p.apply()
	}
	return p.ResponseWriter.Write(b)
}

func (p *privateWriter) Flush() {
	if !p.final {
		p.final = true
		p.apply()
	}
	if f, ok := p.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (p *privateWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := p.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

// Unwrap lets http.ResponseController reach the real writer for deadlines and full-duplex.
func (p *privateWriter) Unwrap() http.ResponseWriter { return p.ResponseWriter }
