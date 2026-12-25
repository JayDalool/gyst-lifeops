package providers

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"lifeops-tracker/internal/models"
)

var ErrNotConfigured = errors.New("provider credentials are not configured")

// ErrHostNotAllowed means a link does not point at the configured provider host,
// so no request (and no credential) was sent.
var ErrHostNotAllowed = errors.New("link host is not the configured Jira host")

type LinkSnapshot struct {
	Title      string
	StatusText string
}

type Provider interface {
	Fetch(context.Context, models.ExternalLink) (LinkSnapshot, error)
}

// httpClient is unexported on purpose: an exported plain client could reach a
// provider host without the spend meter (GYST-199). Only send/guarded use it.
func httpClient() *http.Client { return &http.Client{Timeout: 8 * time.Second} }

// ErrRedirect means the provider answered with a redirect. Redirects are never
// followed, so the credential is never replayed to another address.
var ErrRedirect = errors.New("redirect not followed")

// ErrInvalidLink means the link could not be turned into a request. No request
// was sent and no credential was set.
var ErrInvalidLink = errors.New("invalid link")

var errRedirectRefused = errors.New("redirect refused")

// FetchError is the only error a link fetch returns for a failed fetch. It
// prints repo constants and a status number, never link, token, provider or
// transport text, so it is safe to log and to store.
type FetchError struct {
	Provider string
	Reason   string
	Status   int
	cause    error
}

func (e *FetchError) Error() string {
	if e.Status > 0 {
		return e.Reason + " " + strconv.Itoa(e.Status)
	}
	return e.Reason
}

// Unwrap exposes only ErrRedirect or ErrInvalidLink, never a transport error.
func (e *FetchError) Unwrap() error { return e.cause }

func fail(provider, reason string, status int, cause error) error {
	return &FetchError{Provider: provider, Reason: reason, Status: status, cause: cause}
}

// refuseRedirects turns every 3xx answer into errRedirectRefused before the
// http.Client parses Location, so a malformed Location cannot leak into an error.
type refuseRedirects struct{ next http.RoundTripper }

func (t refuseRedirects) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, errRedirectRefused
	}
	return resp, nil
}

// answerLimit caps one provider answer (GYST-259). Each provider fetches a
// single issue, message or ticket, so real answers are far smaller; 1 MiB
// matches the zoho BodyLimit and google PageLimit. Before the cap, a body that
// never ended grew the decoder's buffer until the process was killed.
const answerLimit = 1 << 20

var errAnswerTooLarge = errors.New("answer too large")

// cappedBody reads at most answerLimit bytes, then probes one more byte: if it
// exists the answer is too large. Callers map any read error to the fixed
// "unreadable answer"; the error carries no body text. Close reaches the
// original body.
type cappedBody struct {
	r    io.ReadCloser
	left int
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		var one [1]byte
		n, err := b.r.Read(one[:])
		if n > 0 {
			return 0, errAnswerTooLarge
		}
		return 0, err
	}
	if len(p) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= n
	return n, err
}

func (b *cappedBody) Close() error { return b.r.Close() }

// ClientWith wraps a test transport for a provider; nil gives nil, which means
// the provider's own client. The result is already guarded (no redirect is ever
// followed), so even a caller that used it directly could not replay a
// credential (GYST-217). Only services/provider_sync.go may call it (guard test).
func ClientWith(rt http.RoundTripper) *http.Client {
	if rt == nil {
		return nil
	}
	c := httpClient()
	c.Transport = rt
	return guarded(c)
}

// guarded returns a copy of c that never follows a redirect. The caller's
// client is not changed. A nil c gives httpClient().
func guarded(c *http.Client) *http.Client {
	if c == nil {
		c = httpClient()
	}
	cp := *c
	base := cp.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	cp.Transport = refuseRedirects{next: base}
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

// newRequest builds a GET request. A link that cannot form one is "invalid
// link" before any header or token exists.
func newRequest(ctx context.Context, provider, endpoint string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil || req == nil {
		return nil, fail(provider, "invalid link", 0, ErrInvalidLink)
	}
	return req, nil
}

// send is the one place a provider request is made. Every Do error becomes a
// fixed reason.
func send(c *http.Client, provider string, req *http.Request) (*http.Response, error) {
	resp, err := guarded(c).Do(req)
	if err != nil {
		var netErr net.Error
		switch {
		case errors.Is(err, errRedirectRefused):
			return nil, fail(provider, "redirect not followed", 0, ErrRedirect)
		case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
			return nil, fail(provider, "timed out", 0, nil)
		}
		return nil, fail(provider, "request failed", 0, nil)
	}
	resp.Body = &cappedBody{r: resp.Body, left: answerLimit}
	return resp, nil
}
