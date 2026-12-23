package services

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"lifeops-tracker/internal/sealbox"
)

// The scoped transport (GYST-201 K2, plan "scope at the call"). A profile in
// code lists the operations an integration may make: method, https, exact
// host, a path template with strict segments, the query keys, and where the
// token goes. The transport refuses anything else BEFORE a connection (other
// host or port, user info, encoded or dot segments, a double slash, an
// Authorization or key header set by the caller, a query key not listed),
// tracks the request, reads the gate, and attaches the token. Callers never
// get the token string. Redirects are off in the client it builds.

// ErrScopeRefused is every refusal of the scope. One text, no detail.
var ErrScopeRefused = errors.New("request outside the integration's scope")

// HeaderPlace is where the token goes: Name: Prefix + token.
type HeaderPlace struct{ Name, Prefix string }

// Operation is one allowed request. Path is a template: literal segments and
// {name} parameters, each parameter one strict segment.
type Operation struct {
	Method string
	Host   string // exact, lower case, no port
	Path   string // "/v1/workouts" or "/repos/{owner}/{repo}/issues/{number}"
	Query  []string
	Header HeaderPlace
}

// Profile is the full list of operations of one integration.
type Profile struct {
	Integration string
	Ops         []Operation
}

var (
	segmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	queryKeyPat    = regexp.MustCompile(`^[A-Za-z_]{1,32}$`)
	hostPattern    = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// sendScopeWords: a profile may not name a send scope or an app password.
var sendScopeWords = []string{"send", "smtp", "app_password", "app-password", "mail.send", "gmail.compose"}

// Validate checks a profile when it is registered. A profile with no
// operation, a bad host or a send scope word fails: startup stops.
func (p Profile) Validate() error {
	if !integrationNamePattern.MatchString(p.Integration) || len(p.Ops) == 0 {
		return ErrCredentialInvalid
	}
	for _, op := range p.Ops {
		if op.Method != http.MethodGet && op.Method != http.MethodPost {
			return ErrCredentialInvalid
		}
		if !hostPattern.MatchString(op.Host) || strings.Contains(op.Host, ":") || strings.Contains(op.Host, "@") {
			return ErrCredentialInvalid
		}
		if !strings.HasPrefix(op.Path, "/") || strings.Contains(op.Path, "//") || strings.Contains(op.Path, "%") {
			return ErrCredentialInvalid
		}
		for _, k := range op.Query {
			if !queryKeyPat.MatchString(k) {
				return ErrCredentialInvalid
			}
		}
		if op.Header.Name == "" || strings.ContainsAny(op.Header.Name+op.Header.Prefix, "\r\n") {
			return ErrCredentialInvalid
		}
		lower := strings.ToLower(op.Path + " " + strings.Join(op.Query, " "))
		for _, w := range sendScopeWords {
			if strings.Contains(lower, w) {
				return ErrCredentialInvalid
			}
		}
	}
	return nil
}

// match reports whether the request is exactly one operation of the profile.
func (p Profile) match(req *http.Request) (Operation, bool) {
	u := req.URL
	if u == nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Port() != "" {
		return Operation{}, false
	}
	if req.Host != "" && req.Host != u.Host {
		return Operation{}, false
	}
	// Encoded segments, dot segments and double slashes are refused whole: the
	// raw path must be the decoded path and contain no percent sign.
	raw := u.EscapedPath()
	if strings.Contains(raw, "%") || strings.Contains(raw, "//") || u.RawPath != "" {
		return Operation{}, false
	}
	for _, op := range p.Ops {
		if op.Method != req.Method || u.Hostname() != op.Host || !pathMatches(op.Path, raw) {
			continue
		}
		if !queryAllowed(op.Query, u.Query(), u.RawQuery) {
			continue
		}
		if req.Header.Get(op.Header.Name) != "" || req.Header.Get("Authorization") != "" || req.Header.Get("Proxy-Authorization") != "" {
			continue
		}
		return op, true
	}
	return Operation{}, false
}

func pathMatches(template, path string) bool {
	ts, ps := strings.Split(template, "/"), strings.Split(path, "/")
	if len(ts) != len(ps) {
		return false
	}
	for i := range ts {
		switch {
		case strings.HasPrefix(ts[i], "{") && strings.HasSuffix(ts[i], "}"):
			if !segmentPattern.MatchString(ps[i]) || ps[i] == "." || ps[i] == ".." {
				return false
			}
		case ts[i] != ps[i]:
			return false
		}
	}
	return true
}

func queryAllowed(allowed []string, q map[string][]string, raw string) bool {
	if strings.Contains(raw, ";") {
		return false
	}
	for k, v := range q {
		ok := false
		for _, a := range allowed {
			if a == k {
				ok = true
			}
		}
		if !ok || len(v) != 1 {
			return false
		}
	}
	return true
}

// TokenSource returns the token for one request. It is called only after the
// scope check and the gate.
type TokenSource func(ctx context.Context) (sealbox.Secret, error)

// ScopedTransport is the RoundTripper. Next is http.DefaultTransport when nil
// (the one place the spend guard of GYST-199 allows it for these hosts).
type ScopedTransport struct {
	Gate    *Integrations
	Profile Profile
	Token   TokenSource
	Next    http.RoundTripper
}

// NewScopedClient builds the client: the scoped transport, no redirects, and
// no way for a caller to read the token.
func NewScopedClient(gate *Integrations, profile Profile, token TokenSource, next http.RoundTripper) (*http.Client, error) {
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	if gate == nil || !gate.known[profile.Integration] || token == nil {
		return nil, ErrIntegrationUnknown
	}
	return &http.Client{
		Transport:     &ScopedTransport{Gate: gate, Profile: profile, Token: token, Next: next},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func (t *ScopedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	op, ok := t.Profile.match(req)
	if !ok {
		closeBody(req)
		return nil, ErrScopeRefused
	}
	// Track first, then read the gate: a revoke between the two cancels it.
	ctx, release, err := t.Gate.Track(req.Context(), t.Profile.Integration)
	if err != nil {
		closeBody(req)
		return nil, err
	}
	tok, err := t.Token(ctx)
	if err != nil {
		release()
		closeBody(req)
		return nil, err
	}
	out := req.Clone(ctx)
	out.Header.Set(op.Header.Name, op.Header.Prefix+string(tok.Reveal()))
	tok.Wipe()
	resp, err := transportOrDefault(t.Next).RoundTrip(out)
	if err != nil {
		release()
		return nil, scrub(err)
	}
	// Tracking ends at body close, not at the headers (C8).
	resp.Body = &trackedBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

// transportOrDefault is the network transport when none was injected. It is the
// one place that names http.DefaultTransport (the spend guard allows this file),
// so a wrapper that needs "the real transport" asks here (GYST-325).
func transportOrDefault(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		return http.DefaultTransport
	}
	return next
}

func closeBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

// scrub drops the request and its headers from a transport error: a url.Error
// wraps the URL, never the header, but nothing from the exchange goes on.
func scrub(err error) error {
	if errors.Is(err, context.Canceled) {
		return ErrIntegrationRevoked
	}
	return errors.New("request failed")
}

type trackedBody struct {
	io.ReadCloser
	release func()
	once    bool
}

func (b *trackedBody) Close() error {
	err := b.ReadCloser.Close()
	if !b.once {
		b.once = true
		b.release()
	}
	return err
}
