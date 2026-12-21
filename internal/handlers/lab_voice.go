package handlers

import (
	"bytes"
	"net/http"
)

// labVoicePage is the only data the VX-1 lab page gets: nothing from the
// database, nothing from the request. Page "lab" matches no navigation entry.
type labVoicePage struct{ Page string }

// lab routes /lab/*. Only exactly /lab/voice exists, and only while
// GYST_LAB_VOICE=1; everything else, trailing slash and %2F spellings
// included, is the ordinary 404 so no looser policy can attach to a near miss.
func (h *Handler) lab(w http.ResponseWriter, r *http.Request) {
	if !h.LabVoice || r.URL.Path != "/lab/voice" || r.URL.EscapedPath() != "/lab/voice" {
		notFound(w, r)
		return
	}
	h.labVoice(w, r)
}

// labVoice serves the VX-1 voice lab (GYST-293). The page needs 'unsafe-eval'
// and the microphone, so on its 200 answer, and only there, it swaps in the
// derived policies. The page is rendered into memory first: a template failure
// must answer 500 with the exact global headers, never the lab grant.
func (h *Handler) labVoice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		methodNotAllowed(w)
		return
	}
	tmpl, err := h.pageTemplate("lab_voice.html")
	if err != nil {
		serverError(w, err)
		return
	}
	var page bytes.Buffer
	if err := tmpl.ExecuteTemplate(&page, "layout", labVoicePage{Page: "lab"}); err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set(cspHeader, labVoiceCSP)
	w.Header().Set("Permissions-Policy", labVoicePermissions)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(page.Bytes())
}
