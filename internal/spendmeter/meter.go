package spendmeter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// Route is one request shape the meter recognises. Anything else is refused.
// Scheme, host, path and query must all match exactly; an empty Scheme means
// https. Only tests name another scheme, for a loopback fake.
type Route struct {
	Provider string
	Scheme   string
	Host     string
	Path     string
	Query    string // exact raw query, "" for none
}

// DefaultRoutes are the only AI endpoints GYST may call: Messages (and the
// beta Messages route the Coach tool loop uses) and Responses.
func DefaultRoutes() []Route {
	return []Route{
		{Provider: "anthropic", Scheme: "https", Host: "api.anthropic.com", Path: "/v1/messages"},
		{Provider: "anthropic", Scheme: "https", Host: "api.anthropic.com", Path: "/v1/messages", Query: "beta=true"},
		{Provider: "openai", Scheme: "https", Host: "api.openai.com", Path: "/v1/responses"},
	}
}

const (
	// maxResponseBytes caps how much of a reply is read before settling.
	maxResponseBytes = 2 << 20
	// maxRequestBytes caps the body read before bounding; the input cap is
	// applied after image data is removed, so this is only a memory guard.
	maxRequestBytes = 8 << 20
	// settleTimeout bounds the reserve and settle writes, which run detached
	// from the request so a cancelled question still settles its row.
	settleTimeout = 5 * time.Second
)

// Meter is the one fail-closed transport for AI sends. It reserves the worst
// case before a request leaves, sends it once, and settles the row from the
// reply before the caller sees the body.
type Meter struct {
	Ledger *Ledger
	// Next performs the real send. Nil means http.DefaultTransport.
	Next   http.RoundTripper
	Routes []Route // nil means DefaultRoutes
}

// Label names the agent, task and class of one AI call. The adapter sets it on
// the request context; a request without one is refused.
type Label struct {
	Agent string
	Task  string
	Class Class
}

type labelKey struct{}

// WithLabel returns ctx carrying the label for the next AI call.
func WithLabel(ctx context.Context, l Label) context.Context {
	return context.WithValue(ctx, labelKey{}, l)
}

func labelFrom(ctx context.Context) (Label, bool) {
	l, ok := ctx.Value(labelKey{}).(Label)
	if !ok || l.Agent == "" || l.Task == "" || (l.Class != ClassNormal && l.Class != ClassUrgent) {
		return Label{}, false
	}
	return l, true
}

// match returns the route the request is for.
func (m *Meter) match(req *http.Request) (Route, bool) {
	routes := m.Routes
	if routes == nil {
		routes = DefaultRoutes()
	}
	if req.Method != http.MethodPost || req.URL == nil || req.URL.User != nil || req.URL.Fragment != "" {
		return Route{}, false
	}
	for _, r := range routes {
		scheme := r.Scheme
		if scheme == "" {
			scheme = "https"
		}
		if req.URL.Scheme == scheme && req.URL.Host == r.Host && req.URL.Path == r.Path && req.URL.RawQuery == r.Query {
			return r, true
		}
	}
	return Route{}, false
}

// RoundTrip implements http.RoundTripper.
func (m *Meter) RoundTrip(req *http.Request) (*http.Response, error) {
	route, ok := m.match(req)
	if !ok {
		closeBody(req)
		return nil, ErrNotRecognised
	}
	provider := route.Provider
	label, ok := labelFrom(req.Context())
	if !ok {
		closeBody(req)
		return nil, ErrNoLabel
	}
	if err := req.Context().Err(); err != nil {
		closeBody(req)
		return nil, err
	}

	body, err := readBody(req)
	if err != nil {
		return nil, err
	}
	if err := validateBody(provider, route.Query, body); err != nil {
		return nil, err
	}
	shape, err := shapeOf(body)
	if err != nil {
		return nil, err
	}
	// OpenAI publishes no image rule for the photo model, so an OpenAI request
	// carrying an image has no verified price and is refused (plan Q5).
	if provider == "openai" && shape.images > 0 {
		return nil, fmt.Errorf("%w: openai image input", ErrNoPrice)
	}
	amount, err := Bound(body)
	if err != nil {
		return nil, err
	}

	settleCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(req.Context()), settleTimeout)
	}

	rctx, cancel := settleCtx()
	id, err := m.Ledger.reserve(rctx, reservation{
		agent: label.Agent, task: label.Task, provider: provider,
		model: shape.model, class: label.Class, amount: amount,
	})
	cancel()
	if err != nil {
		if errors.Is(err, ErrPaused) || errors.Is(err, ErrOperatingLimit) || errors.Is(err, ErrHardCap) {
			return nil, err
		}
		// Any other failure is a ledger that cannot be read or locked. The
		// underlying text is dropped: it is not shown and not logged.
		return nil, ErrLedgerUnreadable
	}

	next := m.Next
	if next == nil {
		next = http.DefaultTransport
	}
	// "No connection" means the transport never obtained one: GotConn did not
	// fire. Only then can nothing have been sent, so only then is a row released.
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	clone := req.Clone(httptrace.WithClientTrace(req.Context(), trace))
	clone.Body = io.NopCloser(bytes.NewReader(body))
	clone.ContentLength = int64(len(body))
	// One send per reservation: with no GetBody the transport can never replay
	// the POST (a reused connection that drops, an HTTP/2 GOAWAY), and the
	// idempotency headers are removed so no layer below treats a resend as safe.
	clone.GetBody = nil
	clone.Header = clone.Header.Clone()
	clone.Header.Del("Idempotency-Key")
	clone.Header.Del("X-Idempotency-Key")

	resp, sendErr := next.RoundTrip(clone)
	if sendErr != nil {
		state, settled := "unclear", (*int64)(nil)
		if !connected.Load() {
			zero := int64(0)
			state, settled = "released", &zero
		}
		m.settle(id, state, settled, 0, 0)
		return nil, sendErr
	}

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	resp.Body.Close()
	if readErr != nil || len(raw) > maxResponseBytes {
		m.settle(id, "unclear", nil, 0, 0)
		return nil, ErrResponseRead
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))

	if resp.StatusCode/100 == 2 {
		if u, ok := parseUsage(raw); ok {
			cost, in, out, priced := usageCost(u, shape.model)
			if priced {
				m.settle(id, "settled", &cost, in, out)
				return resp, nil
			}
		}
	}
	m.settle(id, "unclear", nil, 0, 0)
	return resp, nil
}

// settle writes the outcome with its own context; a failure leaves the row
// 'reserved', which expires after reservationTTL, still counted.
func (m *Meter) settle(id int64, state string, settled *int64, in, out int64) {
	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()
	_ = m.Ledger.settle(ctx, id, state, settled, in, out)
}

// readBody reads the request body and restores it on the request.
func readBody(req *http.Request) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, ErrNotRecognised
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBytes+1))
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(body) > maxRequestBytes {
		return nil, ErrTooLarge
	}
	return body, nil
}

func closeBody(req *http.Request) {
	if req.Body != nil {
		req.Body.Close()
	}
}

// usage is the token counts of one usage block.
type usage struct {
	Model         string `json:"model"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	CacheCreation int64  `json:"cache_creation_input_tokens"`
	CacheRead     int64  `json:"cache_read_input_tokens"`
	// InferenceGeo is the geo the call ran in. Anything but "global" bills 1.1x.
	InferenceGeo string `json:"inference_geo"`
}

type replyUsage struct {
	usage
	Iterations []usage `json:"iterations"`
	// served is the top-level model field of the reply: the model that answered.
	served string
}

// parseUsage reads the usage block of a 2xx reply. A reply without usage is
// not settled (the caller records 'unclear').
func parseUsage(raw []byte) (replyUsage, bool) {
	var reply struct {
		Model string      `json:"model"`
		Usage *replyUsage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Usage == nil {
		return replyUsage{}, false
	}
	u := *reply.Usage
	u.served = reply.Model
	return u, true
}

// usageCost prices a reply. Each iteration is priced at its own model when it
// names one, else at the served model (the reply's top-level model field, or
// the request model when the reply names none); with no iterations the
// top-level usage is priced at the served model. A served model without a
// price is not priced, and the row goes to unclear at its worst case.
// Cache writes are priced at the highest input rate, which errs high.
func usageCost(u replyUsage, requestModel string) (cost, in, out int64, ok bool) {
	if u.served != "" {
		requestModel = u.served
	}
	entries := u.Iterations
	if len(entries) == 0 {
		entries = []usage{u.usage}
	}
	for _, e := range entries {
		model := e.Model
		if model == "" {
			model = requestModel
		}
		p, known := prices[model]
		if !known {
			return 0, 0, 0, false
		}
		// Tenths of a micro-USD, so the 0.1 cache-read rate stays integral.
		tenths := (e.InputTokens*10+e.CacheCreation*cacheWriteMult*10)*p.InPerMTok +
			e.CacheRead*p.InPerMTok + e.OutputTokens*10*p.OutPerMTok
		c := ceilDiv(tenths, 10*1_000_000)
		if e.InferenceGeo != "" && e.InferenceGeo != "global" {
			c = ceilDiv(c*geoNum, geoDen)
		}
		cost += c
		in += e.InputTokens + e.CacheCreation + e.CacheRead
		out += e.OutputTokens
	}
	return cost, in, out, true
}

// unwired refuses every send. Callers that have no meter yet use it so that
// an AI call fails closed instead of going out unmetered.
type unwired struct{}

func (unwired) RoundTrip(req *http.Request) (*http.Response, error) {
	closeBody(req)
	return nil, ErrNotWired
}

// Unwired is the fail-closed transport used until a Meter is wired.
var Unwired http.RoundTripper = unwired{}
