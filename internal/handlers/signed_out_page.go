package handlers

import (
	"bytes"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// GYST-189: a form post that arrives with no valid session gets the styled "You were signed out" page (spec a4)
// instead of the bare text "session expired". The page is offered only when the request is positively proven to
// be a browser form navigation from this site; every other request keeps today's exact answer. Nothing is read
// from or written to the database here, and nothing the person typed is echoed: the body is fixed text plus one
// link whose target is a path on this site.

// signedOutPage is a package var so a test can swap in a template that fails at Execute (the fallback to text).
var signedOutPage = template.Must(template.New("signedout").Parse(`<!doctype html>
<html lang="en" data-theme="light" data-gyst-theme="light">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>Signed out · GYST</title>
<link rel="icon" href="/favicon.ico">
<link rel="icon" type="image/svg+xml" href="/static/favicon.svg">
<meta name="theme-color" content="#F1EFF9" data-light="#F1EFF9" data-dark="#09080F">
<meta name="robots" content="noindex, nofollow">
<script src="/static/js/theme.js?v=appearance-2"></script>
<link rel="preload" href="/static/fonts/Geist-Variable.woff2?v=1.3.0" as="font" type="font/woff2" crossorigin>
<link rel="stylesheet" href="/static/css/ui-tokens.css?v=aurora-2">
<link rel="stylesheet" href="/static/css/ui-accents.css?v=aurora-1">
<link rel="stylesheet" href="/static/css/ui-components.css?v=icons-1.aurora-1.listfocus-1.alerts-1">
<link rel="stylesheet" href="/static/css/ui-nav.css?v=nav-8">
<link rel="stylesheet" href="/static/css/ui-signin.css?v=signin-2">
</head>
<body class="gyst-statepage is-alone">
<main class="gyst-state-main">
<div class="gyst-state-card"><div class="gyst-state8">
<span class="gyst-state8-icon"><svg class="vn-icon" aria-hidden="true" focusable="false"><use href="/static/icons.svg?v=r7-7#i-out"/></svg></span>
<h1 class="gyst-state8-title">You were signed out</h1>
<p class="gyst-state8-text">Your last change was not saved. Sign in and do it again.</p>
<div class="gyst-state8-acts"><a class="gyst-state-btn" href="{{.Href}}">Sign in</a></div>
</div></div>
</main>
</body>
</html>
`))

// signedOutEligible is true only for a browser's own same-origin form navigation. Each header below is set by the
// browser and cannot be set by a script (Sec-Fetch-* are forbidden headers), and a missing or odd value means
// "not proven", which keeps today's text. requireSameOrigin is not used: it lets a request with neither Origin nor
// Referer through, which is not proof of anything.
func signedOutEligible(r *http.Request, path string) bool {
	if r.Method != http.MethodPost || path == "/api" || strings.HasPrefix(path, "/api/") || !acceptsHTML(r.Header.Get("Accept")) {
		return false
	}
	if r.Header.Get("Sec-Fetch-Mode") != "navigate" || r.Header.Get("Sec-Fetch-Dest") != "document" || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// signedOutNext is the Sign in link's target: the page the form was on, path only. The Referer's origin must equal
// the Origin header exactly (scheme, host and port, both browser-set), because sameHostReferer accepts either
// scheme and keeps the query, where a typed search may sit. Anything else, and /login itself, goes to plain /login.
func signedOutNext(r *http.Request) string {
	const plain = "/login"
	ref, err := url.Parse(r.Header.Get("Referer"))
	if err != nil || ref.Opaque != "" || ref.Scheme == "" || ref.Host == "" {
		return plain
	}
	if ref.Scheme+"://"+ref.Host != r.Header.Get("Origin") {
		return plain
	}
	next := safeNextPath(ref.EscapedPath())
	if next == "" || next == "/login" {
		return plain
	}
	return plain + "?next=" + url.QueryEscape(next)
}

// writeSignedOutPage answers with the styled page and reports true, or reports false having written nothing, so
// the caller falls back to today's text. Rendered into a buffer first so a template failure cannot leave a half body.
func writeSignedOutPage(w http.ResponseWriter, r *http.Request, path string) bool {
	if !signedOutEligible(r, path) {
		return false
	}
	var buf bytes.Buffer
	if err := signedOutPage.Execute(&buf, struct{ Href string }{signedOutNext(r)}); err != nil {
		log.Printf("render signed-out page failed")
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write(buf.Bytes())
	return true
}
