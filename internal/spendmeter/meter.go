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
	"strings"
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
	// Gate, when set, is the integration gate (GYST-201 K2b). It is asked
	// before any reservation: a switched-off provider reserves and sends
	// nothing, and a revoke cancels a request in flight. Nil in tests that
	// don't use it.
	Gate Gate
	// Next performs the real send. Nil means http.DefaultTransport.
	Next   http.RoundTripper
	Routes []Route // nil means DefaultRoutes
}

// Gate tracks a running request of one provider and refuses it when that
// provider's integration is switched off. services.Integrations implements it.
type Gate interface {
	Track(ctx context.Context, provider string) (context.Context, func(), error)
}

// ErrIntegrationOff: the provider's integration is switched off. Nothing was
// reserved and nothing was sent.
var ErrIntegrationOff = errors.New("spendmeter: this AI provider is switched off")

// Label names the agent and task of one AI call. The adapter sets it on the
// request context; a request without a known pair is refused. The spending
// class is never taken from the caller: it comes from knownPairs, so nothing a
// request, a setting or a model reply says can pick the urgent line.
type Label struct {
	Agent string
	Task  string
}

// knownPairs is the fixed list of agent/task pairs and the class each is held
// to (plan: Coach chat and meal photos are non-urgent). No urgent pair exists
// today; one is added here, by a reviewed change, when a real alert needs it.
var knownPairs = map[Label]Class{
	{Agent: "coach", Task: "chat"}:        ClassNormal,
	{Agent: "camera", Task: "meal_photo"}: ClassNormal,
	// Secretary v1 chat (GYST-256): one normal-class pair, no urgent one.
	{Agent: "secretary", Task: "chat"}: ClassNormal,
}

type labelKey struct{}

// WithLabel returns ctx carrying the label for the next AI call.
func WithLabel(ctx context.Context, l Label) context.Context {
	return context.WithValue(ctx, labelKey{}, l)
}

// labelFrom returns the label and the class its pair is held to.
func labelFrom(ctx context.Context) (Label, Class, bool) {
	l, ok := ctx.Value(labelKey{}).(Label)
	if !ok {
		return Label{}, "", false
	}
	class, known := knownPairs[l]
	if !known {
		return Label{}, "", false
	}
	return l, class, true
}

// match returns the route the request is for.
func (m *Meter) match(req *http.Request) (Route, bool) {
	routes := m.Routes
	if routes == nil {
		routes = DefaultRoutes()
	}
	if req.Method != http.MethodPost || req.URL == nil || req.URL.User != nil || req.URL.Fragment != "" ||
		req.URL.Opaque != "" || req.URL.ForceQuery {
		return Route{}, false
	}
	// The route is what goes on the wire: the escaped path, not the decoded one
	// (an encoded "/v1/%6Dessages" decodes to a route that is not the one sent),
	// and a Host header that differs from the URL host names another server.
	if req.Host != "" && req.Host != req.URL.Host {
		return Route{}, false
	}
	for _, r := range routes {
		scheme := r.Scheme
		if scheme == "" {
			scheme = "https"
		}
		if req.URL.Scheme == scheme && req.URL.Host == r.Host && req.URL.EscapedPath() == r.Path && req.URL.RawQuery == r.Query {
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
	label, class, ok := labelFrom(req.Context())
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
	// A price row belongs to one provider: a Claude id on OpenAI, or an OpenAI
	// id on Anthropic, is refused here, before any reservation or send
	// (GYST-199 review r2 p8 #4). An unpriced model fails in Bound below.
	if p, ok := prices[shape.model]; ok && p.Provider != provider {
		return nil, fmt.Errorf("%w: model is not sold on this provider", ErrNoPrice)
	}
	if err := checkHeaders(req.Header, provider, route.Query, shape); err != nil {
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

	// The integration gate comes before the reservation (plan review C7): a
	// switched-off provider reserves nothing, and a revoke cancels this request
	// while it is on the wire. Tracking ends when this call returns, which is
	// after the reply has been read.
	if m.Gate != nil {
		tctx, release, gerr := m.Gate.Track(req.Context(), provider)
		if gerr != nil {
			return nil, ErrIntegrationOff
		}
		defer release()
		req = req.WithContext(tctx)
	}

	// A request cancelled while it was being checked never reserves.
	if err := req.Context().Err(); err != nil {
		return nil, err
	}

	settleCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(req.Context()), settleTimeout)
	}

	rctx, cancel := settleCtx()
	id, err := m.Ledger.reserve(rctx, reservation{
		agent: label.Agent, task: label.Task, provider: provider,
		model: shape.model, class: class, amount: amount,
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
	// "No connection" means the transport asked for one (GetConn fired) and never
	// got one (GotConn did not). Only then can nothing have been sent. A
	// RoundTripper that fires no hooks proves nothing, so it is never released.
	var asked, connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { asked.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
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
		if asked.Load() && !connected.Load() {
			zero := int64(0)
			state, settled = "released", &zero
		}
		m.settle(id, state, settled, nil)
		return nil, sendErr
	}

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	resp.Body.Close()
	if readErr != nil || len(raw) > maxResponseBytes {
		m.settle(id, "unclear", nil, nil)
		return nil, ErrResponseRead
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))

	if resp.StatusCode/100 == 2 {
		if u, ok := parseUsage(raw); ok {
			res, st := usageCost(u, shape.model, shape.fallback)
			switch st {
			case priceOK:
				m.settle(id, "settled", &res.cost, &res.tokens)
				return resp, nil
			case priceHeld:
				m.settle(id, "held", nil, &res.tokens)
				return resp, nil
			}
		}
	}
	m.settle(id, "unclear", nil, nil)
	return resp, nil
}

const (
	// anthropicVersion is the one API version GYST sends.
	anthropicVersion = "2023-06-01"
	// fallbackBeta is the one beta header allowed: the named fallback for
	// claude-sonnet-5-5 chat on the beta route (the SDK's server-side-fallback
	// 2026-07-01 value). Fast mode, fallback credit and every other beta change
	// what is billed and are refused.
	fallbackBeta = "server-side-fallback-2026-07-01"
)

// checkHeaders refuses any anthropic-* header but anthropic-version (the one
// pinned value) and a single anthropic-beta naming the fallback, which is only
// for a claude-sonnet-5-5 request on the beta route that carries the fallback.
// Header names are compared without case. Nothing is sent on a refusal.
func checkHeaders(h http.Header, provider, query string, shape requestShape) error {
	// Count by lower-cased name first: the same field under two casings is one
	// field sent twice, and each copy alone would look single.
	values := map[string][]string{}
	for name, vals := range h {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "anthropic-") {
			values[lower] = append(values[lower], vals...)
		}
	}
	for lower, vals := range values {
		switch {
		case provider == "anthropic" && lower == "anthropic-version" && len(vals) == 1 && vals[0] == anthropicVersion:
		case provider == "anthropic" && lower == "anthropic-beta" && len(vals) == 1 && vals[0] == fallbackBeta &&
			query == "beta=true" && shape.model == sonnet55 && shape.fallback:
		default:
			// The header name is fixed text only; its value is never echoed.
			return fmt.Errorf("%w: header %s is not allowed", ErrNotRecognised, lower)
		}
	}
	return nil
}

// settle writes the outcome with its own context; a failure leaves the row
// 'reserved', which expires after reservationTTL, still counted.
func (m *Meter) settle(id int64, state string, settled *int64, tokens *tokenCount) {
	ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
	defer cancel()
	_ = m.Ledger.settle(ctx, id, state, settled, tokens)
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

// maxCount is the largest token count one usage field may report. A real reply
// is far below it (a context is at most a few million tokens); a larger,
// negative, fractional or non-numeric value is an unreadable reading, so the
// row stays at its worst case. The cap also keeps the cost arithmetic far from
// int64 overflow (GYST-199 review p5 #2).
const maxCount = 100_000_000

// maxIterations bounds the entries read from usage.iterations.
const maxIterations = 64

// count is one token count. A pointer to it is nil when the field is absent
// or null, so "not reported" is never read as zero.
type count int64

func (c *count) UnmarshalJSON(b []byte) error {
	s := string(b)
	if s == "" || len(s) > 9 {
		return fmt.Errorf("token count out of range")
	}
	var v int64
	for _, r := range s {
		if r < '0' || r > '9' {
			return fmt.Errorf("token count is not a whole number")
		}
		v = v*10 + int64(r-'0')
	}
	if v > maxCount {
		return fmt.Errorf("token count out of range")
	}
	*c = count(v)
	return nil
}

// usage is the token counts of one usage block.
type usage struct {
	Model         string `json:"model"`
	InputTokens   *count `json:"input_tokens"`
	OutputTokens  *count `json:"output_tokens"`
	CacheCreation *count `json:"cache_creation_input_tokens"`
	CacheRead     *count `json:"cache_read_input_tokens"`
	// CacheDetail splits the cache writes by duration. The two durations bill
	// at different rates, so the total alone cannot be priced exactly.
	CacheDetail *struct {
		Write5m *count `json:"ephemeral_5m_input_tokens"`
		Write1h *count `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	// InputDetails is OpenAI's split of input_tokens: cached_tokens is part of
	// input_tokens, billed at the cached rate.
	InputDetails *struct {
		Cached *count `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	// InferenceGeo is the geo the call ran in. Anything but "global" bills 1.1x,
	// and an Anthropic reply that names none is billed 1.1x too (the plan's
	// unknown-geo rule: when the geo is not known, assume the dearer one).
	// An entry without one inherits the reply's top-level value.
	InferenceGeo string `json:"inference_geo"`
	// ServerToolUse is billed per use and has no price row: any use is unclear.
	ServerToolUse json.RawMessage `json:"server_tool_use"`
}

func (c *count) val() int64 {
	if c == nil {
		return 0
	}
	return int64(*c)
}

// iteration is one entry of usage.iterations. Only a plain "message" entry (or
// one with no type) is priced; any other type bills something GYST has no price
// for, so the row stays at its worst case.
type iteration struct {
	usage
	Type string `json:"type"`
}

type replyUsage struct {
	usage
	Iterations []iteration `json:"iterations"`
	// served is the top-level model field of the reply: the model that answered.
	served string
}

// parseUsage reads the usage block of a 2xx reply. A reply without a usable
// usage object is not settled (the caller records 'unclear').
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

// priceStatus is how a reply's served model priced.
type priceStatus int

const (
	priceUnpriced priceStatus = iota // not a model GYST may price: unclear, counts toward the pause
	priceOK                          // priced
	priceHeld                        // a dated name of a priced model, billing not verified: held, no pause
)

// datedSnapshotsBilledAsBase says a dated snapshot of a priced model (OpenAI
// "-YYYY-MM-DD", Anthropic "-YYYYMMDD") is billed at the base model's price.
// It is false because no provider page read on 2026-12-13 says so: Anthropic's
// model-ids page says current (4.6 and later) IDs are dateless pinned snapshots
// and states nothing about billing a dated name; OpenAI's pricing and
// gpt-6.1-sol pages mention no snapshot pricing. While false, a dated served
// name holds the worst case (state 'held') and does not count toward the
// three-in-a-row pause. Set it true only on a page that says so.
var datedSnapshotsBilledAsBase = false

// datedBase returns the base id when served is exactly base plus a valid date
// suffix in the provider's own form, else "". Claude ids use -YYYYMMDD, all
// others -YYYY-MM-DD. A wrong family, "-mini", "-latest" or a bad date has no base.
func datedBase(served string) string {
	layout, n := "2006-01-02", 11
	if strings.HasPrefix(served, "claude-") {
		layout, n = "20060102", 9
	}
	if len(served) <= n || served[len(served)-n] != '-' {
		return ""
	}
	if _, err := time.Parse(layout, served[len(served)-n+1:]); err != nil {
		return ""
	}
	return served[:len(served)-n]
}

// resolveModel maps a served model name to the id it is priced at. A name counts
// only if it is exactly an allowed id (the requested model, or the named
// fallback when the request carried one), or exactly such an id plus a date
// suffix. allowed ids must have a verified price.
func resolveModel(served string, allowed []string) (string, priceStatus) {
	for _, a := range allowed {
		if _, ok := prices[a]; ok && served == a {
			return a, priceOK
		}
	}
	if base := datedBase(served); base != "" {
		for _, a := range allowed {
			if _, ok := prices[a]; ok && base == a {
				if datedSnapshotsBilledAsBase {
					return a, priceOK
				}
				return a, priceHeld
			}
		}
	}
	return "", priceUnpriced
}

// usageCost prices a reply. Each iteration is priced at its own model when it
// names one, else at the served model (the reply's top-level model field, or
// the request model when the reply names none); with no iterations the
// top-level usage is priced at the served model. Names resolve through
// resolveModel: a served model that is not the requested id (or the named
// fallback), or a dated name while datedSnapshotsBilledAsBase is false, is not
// priced and the row stays at its worst case.
//
// A reading is complete only if every entry reports input and output tokens;
// a missing field is not zero, so one incomplete entry (even beside a valid
// one) keeps the whole row at its worst case. Top-level server-tool use is
// checked even when iterations carry the tokens, and the top-level geo is
// inherited by an entry that names none (GYST-199 review p5 #2).
func usageCost(u replyUsage, requestModel string, fallback bool) (res costResult, st priceStatus) {
	allowed := []string{requestModel}
	if fallback {
		allowed = append(allowed, fallbackModel)
	}
	// The answering model is checked on its own, before any entry is priced: a
	// valid iteration must not vouch for an unverified top-level or usage model,
	// and provider text is never stored (GYST-199 review r2 p5 #2, p8 #5).
	served := requestModel
	st = priceOK
	for _, name := range []string{u.served, u.usage.Model} {
		if name == "" {
			continue
		}
		base, es := resolveModel(name, allowed)
		if es == priceUnpriced {
			return costResult{}, priceUnpriced
		}
		if es == priceHeld {
			st = priceHeld
		}
		served = base
	}
	if usesServerTools(u.ServerToolUse) {
		return costResult{}, priceUnpriced
	}
	entries := []usage{u.usage}
	if len(u.Iterations) > 0 {
		if len(u.Iterations) > maxIterations {
			return costResult{}, priceUnpriced
		}
		entries = entries[:0]
		for _, it := range u.Iterations {
			if it.Type != "" && it.Type != "message" {
				return costResult{}, priceUnpriced
			}
			e := it.usage
			if e.InferenceGeo == "" {
				e.InferenceGeo = u.InferenceGeo
			}
			entries = append(entries, e)
		}
	}
	for _, e := range entries {
		if e.InputTokens == nil || e.OutputTokens == nil || usesServerTools(e.ServerToolUse) {
			return costResult{}, priceUnpriced
		}
		name := e.Model
		if name == "" {
			name = served
		}
		// Only the validated base id is stored as the served model.
		base, es := resolveModel(name, allowed)
		if es == priceUnpriced {
			return costResult{}, priceUnpriced
		}
		if es == priceHeld {
			st = priceHeld
		}
		p := prices[base]
		input := e.InputTokens.val()
		cacheWrite, cacheRead := e.CacheCreation.val(), e.CacheRead.val()
		if e.InputDetails != nil && e.InputDetails.Cached != nil {
			// OpenAI: cached tokens are part of input_tokens. Split them out
			// so they are billed at the cached rate, not the full input rate.
			cached := e.InputDetails.Cached.val()
			if !p.CachedInInput || cached > input {
				return costResult{}, priceUnpriced
			}
			input -= cached
			cacheRead += cached
		}
		// Cache writes are priced at the duration the reply reports. A total
		// the durations do not add up to is ambiguous billing: held unclear.
		var w5, w1 int64
		if cacheWrite > 0 || e.CacheDetail != nil {
			if e.CacheDetail == nil {
				return costResult{}, priceUnpriced
			}
			w5, w1 = e.CacheDetail.Write5m.val(), e.CacheDetail.Write1h.val()
			if w5+w1 != cacheWrite {
				return costResult{}, priceUnpriced
			}
		}
		// Hundredths of a micro-USD, so the 1.25x write and 0.1 read rates stay integral.
		hundredths := (input*100+w5*cacheWrite5mHundredths+w1*cacheWrite1hHundredths)*p.InPerMTok +
			cacheRead*100*p.CacheReadPerMTok + e.OutputTokens.val()*100*p.OutPerMTok
		c := ceilDiv(hundredths, 100*1_000_000)
		geoKnownGlobal := e.InferenceGeo == "global"
		if p.Provider == "openai" {
			geoKnownGlobal = e.InferenceGeo == "" || e.InferenceGeo == "global"
		}
		if !geoKnownGlobal {
			c = ceilDiv(c*geoNum, geoDen)
		}
		res.cost += c
		res.tokens.in += input + cacheWrite + cacheRead
		res.tokens.out += e.OutputTokens.val()
		res.tokens.cacheWrite += cacheWrite
		res.tokens.cacheRead += cacheRead
	}
	// A reply that counts no input at all is not a real reading ({"usage":{}}):
	// settling it would settle a call at 0.
	if res.tokens.in == 0 {
		return costResult{}, priceUnpriced
	}
	res.tokens.served = served
	return res, st
}

// costResult is a priced reply: its cost and the counts that go on the row.
type costResult struct {
	cost   int64
	tokens tokenCount
}

// usesServerTools says whether a server_tool_use block records any use. A block
// that cannot be read counts as a use.
func usesServerTools(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var counts map[string]any
	if err := json.Unmarshal(raw, &counts); err != nil {
		return true
	}
	for _, v := range counts {
		if n, ok := v.(float64); !ok || n != 0 {
			return true
		}
	}
	return false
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
