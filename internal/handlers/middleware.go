package handlers

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"

	"lifeops-tracker/internal/services"
)

// sessionCookieName is the browser's half of a session. Only its SHA-256 hash
// is ever stored server-side.
const sessionCookieName = "gyst_session"

// unsafeMethod reports whether a method can change state, and therefore needs
// the cross-site guard. GET and HEAD are excluded because they must not change
// anything; if one of them does, the guard is not the bug to fix.
func unsafeMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// requireSameOrigin rejects cross-site state-changing requests, and reports
// whether the caller should stop. Two independent signals, because each covers
// a gap in the other: Sec-Fetch-Site catches the ordinary cross-site form post,
// and the Origin host comparison catches a same-site request from a sibling
// host, which Sec-Fetch-Site reports as "same-site" rather than "cross-site".
//
// A request carrying neither header is allowed: that is a non-browser client
// such as the Apple Health Shortcut, which cannot be driven by a hostile page
// and authenticates with a bearer token rather than a cookie.
func requireSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		http.Error(w, "cross-site submission rejected", http.StatusForbidden)
		return true
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host != r.Host || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			http.Error(w, "cross-site submission rejected", http.StatusForbidden)
			return true
		}
	}
	return false
}

// authExemptPath reports whether a path is reachable without a session.
//
// Every entry here is either a credential-free page needed to obtain a session,
// or a route that carries its own credential. Nothing is exempt merely for
// convenience, and the list is asserted entry by entry in the tests so it
// cannot grow silently.
func authExemptPath(path string) bool {
	switch path {
	case "/login", "/logout":
		// /login is how a session is obtained. /logout clears the cookie and
		// must work even when the session it refers to has already lapsed.
		return true
	}
	// The Health API authenticates with its own bearer token and is called by
	// the Apple Health Shortcut, which has no cookie jar.
	if path == "/api/health" || strings.HasPrefix(path, "/api/health/") {
		return true
	}
	// n8n reports workflow events to exactly this path with its own bearer
	// token (GYST_N8N_EVENT_TOKEN); n8n has no cookie jar. An exact match, not
	// a prefix, so nothing under /api/automation inherits the exemption.
	if path == "/api/automation/events" {
		return true
	}
	// Tokenized calendar feeds carry their own token and are fetched by
	// external calendar clients - Apple Calendar, Google Calendar - which never
	// send a session cookie. Putting these behind the session would silently
	// break every existing subscription.
	if strings.HasPrefix(path, "/calendar/feed/") {
		return true
	}
	return false
}

// recoveryKey marks a request context as accepted by the recovery listener.
type recoveryKey struct{}

// WithRecoveryListener is called from http.Server.BaseContext of the recovery
// server only (GYST-230). The listening socket that accepted the connection is
// the one fact a client cannot choose, unlike Host or any forwarding header.
func WithRecoveryListener(ctx context.Context) context.Context {
	return context.WithValue(ctx, recoveryKey{}, true)
}

func onRecoveryListener(ctx context.Context) bool {
	v, _ := ctx.Value(recoveryKey{}).(bool)
	return v
}

// credentialPath is authExemptPath without /login and /logout: the routes that
// carry their own credential and keep their rules whatever the sign-in mode.
func credentialPath(path string) bool {
	return path != "/login" && path != "/logout" && authExemptPath(path)
}

// recoveryHostOK stops DNS rebinding: requireSameOrigin accepts an Origin equal
// to r.Host, so a hostile name resolving to this host would pass it. Port is
// ignored; X-Forwarded-Host is never read.
func (h *Handler) recoveryHostOK(r *http.Request) bool {
	host := strings.ToLower(r.Host)
	if hh, _, err := net.SplitHostPort(host); err == nil {
		host = hh
	}
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	for _, allowed := range h.RecoveryHosts {
		if host == strings.ToLower(allowed) {
			return true
		}
	}
	return false
}

// refuseAuthOffAddress answers a request that sign-in-off mode will not serve
// on this address. Nothing is read from the body and nothing is written.
func (h *Handler) refuseAuthOffAddress(w http.ResponseWriter, r *http.Request, path string) {
	h.log().Warn("sign-in off: request refused on this address", "event", "auth.disabled.refused", "route", routeLabel(path), "request_id", requestIDFrom(r.Context()))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Sign-in is off on this address.", http.StatusForbidden)
}

// normalizePath gives a stable leading-slash form for matching, so "/login/"
// and "//login" cannot slip past the exempt list as unmatched paths.
func normalizePath(raw string) string {
	trimmed := strings.Trim(raw, "/")
	if trimmed == "" {
		return "/"
	}
	return "/" + trimmed
}

// sessionToken reads the raw session token from the request cookie.
func sessionToken(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	return cookie.Value
}

// Authenticated wraps the web handler so that every route requires a session
// except the ones authExemptPath allows, and every state-changing request from
// a browser must be same-origin.
func (h *Handler) Authenticated() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := normalizePath(r.URL.Path)

		if h.AuthDisabled {
			h.log().Warn("authentication disabled (GYST_AUTH_DISABLED); serving unauthenticated", "event", "auth.disabled", "method", r.Method, "route", routeLabel(path), "request_id", requestIDFrom(r.Context()))
			// Routes with their own credential keep their rules in both modes (GYST-230).
			if credentialPath(path) {
				h.ServeHTTP(w, r)
				return
			}
			// GYST-230: the cross-site guard sits after this mode split on purpose. It used to
			// run only in the sign-in-on branch, so with sign-in off a hostile page could
			// change data. Pages are answered only on the recovery listener, on a known Host.
			if !onRecoveryListener(r.Context()) || !h.recoveryHostOK(r) {
				h.refuseAuthOffAddress(w, r, path)
				return
			}
			if unsafeMethod(r.Method) {
				if requireSameOrigin(w, r) {
					return
				}
				// The recovery address is plain http, so an https Origin is not this site.
				if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+r.Host {
					http.Error(w, "cross-site submission rejected", http.StatusForbidden)
					return
				}
			}
			// Auth off is local work: the exempt routes keep their text answers here too.
			if !authExemptPath(path) {
				markPageView(w, r, path)
			}
			h.ServeHTTP(w, r)
			return
		}

		if authExemptPath(path) {
			h.ServeHTTP(w, r)
			return
		}

		token := sessionToken(r)
		renewedUntil, err := h.Service.CheckSession(token)
		if err != nil {
			h.denyUnauthenticated(w, r, path)
			return
		}
		if !renewedUntil.IsZero() {
			// Keep the cookie's expiry in step with the session it names.
			h.setSessionCookie(w, r, token, renewedUntil)
		}

		// Only cookie-authenticated routes need the cross-site guard; the
		// exempt routes above use bearer or path tokens, which a hostile page
		// cannot make the browser attach.
		if unsafeMethod(r.Method) && requireSameOrigin(w, r) {
			return
		}

		// GYST-188: only a request that got this far (valid session, same origin) can be answered with the
		// styled 404 and 500 pages. Nothing is written or changed here; the flag is a field on the recorder.
		markPageView(w, r, path)
		h.ServeHTTP(w, r)
	})
}

// denyUnauthenticated answers a request that has no valid session. A browser
// navigation is sent to the login page; anything programmatic gets a 401 it can
// act on rather than an HTML page it would have to parse.
func (h *Handler) denyUnauthenticated(w http.ResponseWriter, r *http.Request, path string) {
	// Never let an authentication decision be reused from a cache.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Cookie")

	if strings.HasPrefix(path, "/api/") || r.Header.Get("Sec-Fetch-Mode") == "cors" {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	// GYST-189: a browser's own same-origin form post gets the styled page; anything not proven to be that falls through.
	if writeSignedOutPage(w, r, path) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// A state-changing request cannot be meaningfully replayed after
		// login, so say so rather than redirecting to a page that would drop it.
		http.Error(w, "session expired", http.StatusUnauthorized)
		return
	}

	target := "/login"
	// GYST-291: the provider's return carries a one-time code and state in its
	// query. Neither may ride into a login URL (history, referrers, logs), so an
	// OAuth callback goes to plain /login with no next. Exact registry paths only;
	// every other path keeps its next. (A deviation from the plan, noted for GYST-306.)
	if h.isOAuthCallbackPath(path) {
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}
	if next := safeNextPath(r.URL.RequestURI()); next != "" && next != "/login" {
		target += "?next=" + url.QueryEscape(next)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// safeNextPath keeps a post-login redirect on this site. It accepts only a
// rooted path: anything scheme-relative ("//evil.example") or absolute would
// turn the login page into an open redirect.
func safeNextPath(candidate string) string {
	if !isLocalPath(candidate) {
		return ""
	}
	return candidate
}

// contentSecurityPolicy is the policy sent on every response. script-src is
// 'self' only: no inline script, no eval, no nonce. style-src keeps
// 'unsafe-inline' because templates use style attributes (progress widths,
// SVG stop-color, route positions); CSSOM writes from JS are not affected.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self'; connect-src 'self'; font-src 'self'; worker-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// cspHeader is Report-Only for the first deploy. Report-Only never enforces
// frame-ancestors, so X-Frame-Options: DENY carries clickjacking protection
// until it is enforced. Enforcing is NOT a one-line change since GYST-291:
// Connect answers a form POST with a 303 to the provider's sign-in host, and an
// enforced form-action 'self' blocks that redirect. Enforcing needs the provider
// sign-in hosts allowed in form-action, or a change to how Connect redirects.
const cspHeader = "Content-Security-Policy-Report-Only"

// permissionsPolicy is the global Permissions-Policy: every powerful feature
// off, the microphone included.
const permissionsPolicy = "camera=(), microphone=(), geolocation=(), payment=(), usb=()"

// The VX-1 lab page (GYST-293) is the one route that needs more. vosk runs
// WebAssembly (and emscripten glue that evaluates code) in a blob: worker and
// listens to the microphone. Both policies below are derived from the globals so
// they cannot drift: the only differences are 'wasm-unsafe-eval' and
// 'unsafe-eval' in script-src, blob: in worker-src, and microphone=(self).
// Only the 200 answer of /lab/voice sends them; every other response of every
// route, that route's own 303, 404, 405 and 500 included, keeps the globals.
var (
	labVoiceCSP = withSources(withSources(contentSecurityPolicy, "script-src", "'wasm-unsafe-eval'", "'unsafe-eval'"),
		"worker-src", "blob:")
	labVoicePermissions = strings.Replace(permissionsPolicy, "microphone=()", "microphone=(self)", 1)
)

// withSources appends sources to one named directive of a policy. A missing
// directive panics at start-up: a silent no-op would leave the lab page
// without the grant it was derived for, or worse, hide that the global shape
// changed.
func withSources(policy, directive string, sources ...string) string {
	parts := strings.Split(policy, "; ")
	for i, part := range parts {
		if part == directive || strings.HasPrefix(part, directive+" ") {
			parts[i] = part + " " + strings.Join(sources, " ")
			return strings.Join(parts, "; ")
		}
	}
	panic("handlers: content security policy has no " + directive + " directive")
}

// SecurityHeaders sets the browser security headers before the wrapped handler
// runs, so errors, redirects and http.Error responses carry them too.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set(cspHeader, contentSecurityPolicy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Permissions-Policy", permissionsPolicy)
		// GYST-220 c6: a feed URL holds its token, so no answer on a feed path
		// (200, 404, 405, 500) may send it on as a referrer or be cached. Only
		// here: no-referrer on Settings would make its forms post Origin: null,
		// which requireSameOrigin refuses with 403.
		if feedPath(r.URL.Path) {
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// feedPath reports whether a path is under /calendar/feed in any spelling
// (doubled or trailing slashes), so a near miss can only gain the headers.
func feedPath(path string) bool {
	parts := strings.FieldsFunc(path, func(c rune) bool { return c == '/' })
	return len(parts) >= 2 && parts[0] == "calendar" && parts[1] == "feed"
}

// isOAuthCallbackPath reports whether path is exactly one of the registry's
// callback paths (path is already normalised). Without a connector the fixed
// registry paths are used, so the answer never depends on wiring.
func (h *Handler) isOAuthCallbackPath(path string) bool {
	providers := map[string]services.OAuthProvider{}
	if h.OAuth != nil {
		providers = h.OAuth.Providers
	} else if reg, err := services.NewOAuthRegistry("ca"); err == nil {
		providers = reg
	}
	for _, p := range providers {
		if path == p.CallbackPath {
			return true
		}
	}
	return false
}
