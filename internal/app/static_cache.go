package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
)

// assetCacheControl is the one value a browser may keep a versioned /static
// file under. "private" keeps a shared proxy from storing it. The Caddyfile
// holds the same literal (a test pins the two together).
const assetCacheControl = "private, max-age=31536000, immutable"

// assetPins is web/static/asset-pins.json: linked maps a file to the ?v= its
// pages link now, history maps "file?v=pin" to the sha256 of the bytes that pin
// stands for. CI keeps history append-only, so a pin never changes meaning.
type assetPins struct {
	linked map[string]string
}

type assetLedger struct {
	Linked  map[string]string `json:"linked"`
	History map[string]string `json:"history"`
}

// loadAssetPins hashes every linked file once at startup. A file whose bytes no
// longer match its pin is left out, so it keeps today's header. A missing
// ledger means nothing is eligible.
func loadAssetPins(staticDir string) (*assetPins, error) {
	out := &assetPins{linked: map[string]string{}}
	raw, err := os.ReadFile(filepath.Join(staticDir, "asset-pins.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var l assetLedger
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, err
	}
	for path, pin := range l.Linked {
		want, ok := l.History[path+"?v="+pin]
		if !ok || path != filepath.ToSlash(filepath.Clean(path)) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(staticDir, filepath.FromSlash(path)))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) == want {
			out.linked[path] = pin
		}
	}
	return out, nil
}

// wrap adds the long header to an eligible answer only: GET or HEAD, the
// query is exactly v=<linked pin>, no Range, and the file server answers 200 or
// 304. The header is set in WriteHeader, so 404, redirects, 206 and errors never
// get it. The marker lets Caddy replace its blanket no-store on the public
// site; it is only ever sent here, before sign-in is involved.
func (p *assetPins) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.eligible(r) {
			w = &assetWriter{ResponseWriter: w}
		}
		next.ServeHTTP(w, r)
	})
}

const staticPrefix = "/static/"

func (p *assetPins) eligible(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	// A percent-escaped spelling (css%2Fui-nav.css) decodes to the pinned path but
	// is a different URL; it must not carry the long header (GYST-171 security LOW).
	if r.URL.RawPath != "" {
		return false
	}
	if r.Header.Get("Range") != "" || len(r.URL.Path) <= len(staticPrefix) || r.URL.Path[:len(staticPrefix)] != staticPrefix {
		return false
	}
	pin, ok := p.linked[r.URL.Path[len(staticPrefix):]]
	return ok && r.URL.RawQuery == "v="+pin
}

type assetWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *assetWriter) WriteHeader(code int) {
	if !w.wrote {
		w.wrote = true
		if code == http.StatusOK || code == http.StatusNotModified {
			w.Header().Set("Cache-Control", assetCacheControl)
			w.Header().Set("X-Gyst-Asset", "immutable")
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *assetWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *assetWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
