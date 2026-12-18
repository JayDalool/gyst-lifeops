package handlers

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"lifeops-tracker/internal/panicsafe"
)

// GYST-218: a panic in a handler must answer 500 with a reference and log only the panic's type, its code
// place, the route label and the reference. net/http's own recover writes the value, the client address and
// the stack to the container log and gives the client no answer at all.

// dropQuery keeps the path of a local path-and-query and drops the query and fragment.
func dropQuery(p string) string {
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		return p[:i]
	}
	return p
}

// restoreHeaders puts h back to snap, then keeps only the Set-Cookie values the handler added (sign-in and
// sign-out set them before they can fail). Everything else the handler set or overwrote, such as Location,
// Content-Disposition, X-Request-Id or a security header, is undone so it cannot carry request text.
func restoreHeaders(h, snap http.Header) {
	had := map[string]bool{}
	for _, c := range snap["Set-Cookie"] {
		had[c] = true
	}
	var added []string
	for _, c := range h["Set-Cookie"] {
		if !had[c] {
			added = append(added, c)
		}
	}
	for k := range h {
		delete(h, k)
	}
	for k, v := range snap {
		h[k] = append([]string(nil), v...)
	}
	for _, c := range added {
		h.Add("Set-Cookie", c)
	}
}

// guardWriter tells PanicGuard whether the answer has started. It keeps the optional interfaces the writers
// below it offer, so static files keep their sendfile path.
type guardWriter struct {
	http.ResponseWriter
	wrote  bool
	status int // the status sent, for the log line of a panic after the answer started
}

// start marks the answer as begun; an implicit start (Write, ReadFrom, Flush) sends 200.
func (g *guardWriter) start() {
	if !g.wrote {
		g.wrote, g.status = true, http.StatusOK
	}
}

func (g *guardWriter) WriteHeader(code int) {
	// 1xx (except 101) are interim and not the answer.
	if !g.wrote && (code >= 200 || code == http.StatusSwitchingProtocols) {
		g.wrote, g.status = true, code
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *guardWriter) Write(p []byte) (int, error) {
	g.start()
	return g.ResponseWriter.Write(p)
}

type onlyWriter struct{ io.Writer }

func (g *guardWriter) ReadFrom(src io.Reader) (int64, error) {
	g.start()
	if rf, ok := g.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(onlyWriter{g.ResponseWriter}, src)
}

func (g *guardWriter) Flush() {
	g.start()
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *guardWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	g.start()
	if hj, ok := g.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (g *guardWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// PanicGuard is the outer guard for every route, including the ones RequestLog does not wrap (static files,
// manifest, service worker, healthz). A panic RequestLog already handled does not reach it, except
// http.ErrAbortHandler, which passes through untouched. A nil logger means slog.Default().
func PanicGuard(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshot := w.Header().Clone()
		g := &guardWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			typ, at := panicsafe.Describe(v)
			id := newRequestID()
			attrs := []slog.Attr{
				slog.String("request_id", id),
				slog.String("method", r.Method),
				slog.String("route", routeLabel(r.URL.Path)),
			}
			if g.wrote {
				attrs = append(attrs, slog.Int("status", g.status), slog.Bool("aborted", true))
				attrs = append(attrs, slog.String("panic_type", typ), slog.String("panic_at", at))
				logger.LogAttrs(r.Context(), slog.LevelError, "request failed", attrs...)
				panic(http.ErrAbortHandler)
			}
			restoreHeaders(w.Header(), snapshot)
			w.Header().Set(requestIDHeader, id)
			writeError(w, http.StatusInternalServerError, "Something went wrong.", nil)
			attrs = append(attrs, slog.Int("status", http.StatusInternalServerError),
				slog.String("panic_type", typ), slog.String("panic_at", at))
			logger.LogAttrs(r.Context(), slog.LevelError, "request failed", attrs...)
		}()
		next.ServeHTTP(g, r)
	})
}
