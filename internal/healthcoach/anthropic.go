package healthcoach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/shared"

	"lifeops-tracker/internal/spendmeter"
)

// anthropicBaseURL is unexported and constant in a normal build so an
// environment variable can't redirect health data and the key elsewhere
// (#243). Only anthropic_browsercheck.go, compiled with the browsercheck tag,
// can change it, and only to a loopback address.
var anthropicBaseURL = "https://api.anthropic.com/"

// DefaultAnthropicModel is what a blank chat or photo model means. Sonnet 5.5
// is the everyday model (GYST-199 c6); Opus runs only when Jay names it in
// Settings or the environment, and never carries a fallback.
const DefaultAnthropicModel = "claude-sonnet-5-5"

// namedFallbackModel is the only fallback the meter allows, and only for chat on
// DefaultAnthropicModel. Photos and every other model carry none.
const namedFallbackModel = "claude-sonnet-5"

// maxSteps bounds the tool loop: a handful of reads, then an answer.
const maxSteps = 6

// Anthropic calls the Claude Messages API through the official Go SDK.
type Anthropic struct {
	client     anthropic.Client
	model      string
	photoModel string

	// The four options below are for the Secretary only (GYST-256). All are zero
	// for the Coach and the camera, whose requests stay byte for byte as they were.
	label        *spendmeter.Label
	noFallback   bool
	contentCheck func(string) error
	boundary     SendBoundary
	// onRefusedInput is told which tool's input the content check refused, so the
	// owner of that tool can write its one audit row (GYST-269 S16). Optional.
	onRefusedInput func(ctx context.Context, tool string)
}

// SendBoundary runs before every request of a tool loop, innermost before the
// meter. It returns a release function that runs when the request has ended, or
// an error that stops the request before it reserves or sends anything.
type SendBoundary func(ctx context.Context) (release func(), err error)

// SecretaryLabel is the spending label of the Secretary's chat (GYST-256).
var SecretaryLabel = spendmeter.Label{Agent: "secretary", Task: "chat"}

// WithSpendLabel sets the label the spend ledger records instead of the Coach's.
func (a *Anthropic) WithSpendLabel(l spendmeter.Label) *Anthropic {
	a.label = &l
	return a
}

// WithoutFallback sends no fallback model and no fallback beta (GYST-256 R4).
func (a *Anthropic) WithoutFallback() *Anthropic {
	a.noFallback = true
	return a
}

// WithContentCheck makes Respond check every text block, every tool input and the
// joined reply before any of it is reused, run or returned. A non-nil error from
// check stops the loop with that error: no tool runs and no further request goes.
func (a *Anthropic) WithContentCheck(check func(string) error) *Anthropic {
	a.contentCheck = check
	return a
}

// WithRefusedToolInput sets a hook that runs when the content check refuses a
// tool's input. It gets the tool name only, never the input.
func (a *Anthropic) WithRefusedToolInput(fn func(ctx context.Context, tool string)) *Anthropic {
	a.onRefusedInput = fn
	return a
}

// noteRefusedInputs calls the hook for each tool_use block whose own input the
// content check refuses.
func (a *Anthropic) noteRefusedInputs(ctx context.Context, resp *anthropic.BetaMessage) {
	if a.onRefusedInput == nil || a.contentCheck == nil {
		return
	}
	for _, block := range resp.Content {
		if b, ok := block.AsAny().(anthropic.BetaToolUseBlock); ok && a.contentCheck(b.JSON.Input.Raw()) != nil {
			a.onRefusedInput(ctx, b.Name)
		}
	}
}

// WithSendBoundary installs b ahead of the meter for every request.
func (a *Anthropic) WithSendBoundary(b SendBoundary) *Anthropic {
	a.boundary = b
	return a
}

// SecretaryReady reports whether every Secretary protection is in place: the
// Secretary's own label, no fallback, a content check and a send boundary. The
// turn code refuses a provider for which this is false (fails closed).
func (a *Anthropic) SecretaryReady() bool {
	return a.label != nil && *a.label == SecretaryLabel && a.noFallback && a.contentCheck != nil && a.boundary != nil
}

// Model reports the chat model, so a wiring test can prove it is pinned.
func (a *Anthropic) Model() string { return a.model }

// WithPhotoModel sets the model used for meal photos; empty keeps the default.
func (a *Anthropic) WithPhotoModel(model string) *Anthropic {
	if m := strings.TrimSpace(model); m != "" {
		a.photoModel = m
	}
	return a
}

// PhotoModel reports the model used for meal photos, so wiring tests can prove
// the saved or environment photo model reaches the adapter.
func (a *Anthropic) PhotoModel() string { return a.photoModelName() }

func (a *Anthropic) photoModelName() string {
	if a.photoModel != "" {
		return a.photoModel
	}
	return DefaultAnthropicModel
}

// NewAnthropic builds the adapter. The key is passed explicitly and kept
// only inside the SDK client. Every send goes through meter (GYST-199): a nil
// meter fails closed through spendmeter.Unwired.
func NewAnthropic(apiKey, model string, meter http.RoundTripper) *Anthropic {
	return newAnthropic(apiKey, model, meter)
}

// newAnthropic requires the meter, so no path builds an unmetered client; a nil
// meter fails closed through spendmeter.Unwired. Tests point it at a local server.
func newAnthropic(apiKey, model string, meter http.RoundTripper, extra ...option.RequestOption) *Anthropic {
	if meter == nil {
		meter = spendmeter.Unwired
	}
	if model == "" {
		model = DefaultAnthropicModel
	}
	a := &Anthropic{model: model}
	// The protected options go LAST so no extra option can replace them
	// (GYST-199 review): a later WithHTTPClient would drop the meter, a later
	// WithMaxRetries would allow a second send under one reservation.
	opts := []option.RequestOption{
		// The library's own environment reads (ANTHROPIC_AUTH_TOKEN, profile
		// files, ANTHROPIC_CUSTOM_HEADERS) must not add a token or headers to
		// requests that carry meal photos (#245 security review). The key is
		// always the explicit one below.
		option.WithoutEnvironmentDefaults(),
		// Pinned so an environment variable (ANTHROPIC_BASE_URL) can't redirect
		// health data and the key elsewhere. Tests override it explicitly.
		option.WithBaseURL(anthropicBaseURL),
		option.WithAPIKey(apiKey),
		option.WithRequestTimeout(60 * time.Second),
	}
	opts = append(opts, extra...)
	opts = append(opts,
		// A redirect would replay the photo and the x-api-key header to another
		// host, which pinning the first URL does not prevent (docs/RULES.md
		// §1.6). The 3xx comes back as an ordinary error instead.
		option.WithHTTPClient(&http.Client{
			Transport:     meter,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}),
		// One send per ledger reservation (GYST-199): the SDK never retries, so a
		// busy answer is shown to Jay, who asks again himself.
		option.WithMaxRetries(0),
		option.WithMiddleware(noRetryOnCredit),
		option.WithMiddleware(a.atBoundary),
	)
	a.client = anthropic.NewClient(opts...)
	return a
}

// atBoundary is the Secretary's send boundary (GYST-256). It wraps the meter, so
// the check and the reservation happen under one hold. With no boundary set (the
// Coach, the camera) it passes the request straight on.
func (a *Anthropic) atBoundary(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	if a.boundary == nil {
		return next(req)
	}
	release, err := a.boundary(req.Context())
	if err != nil {
		return nil, err
	}
	defer release()
	return next(req)
}

func (a *Anthropic) Name() string { return "anthropic" }

// checkReply applies the content check, when one is set, to each text block, to
// each tool input and to the text blocks joined as Respond will return them: a
// card number split across two blocks passes each alone and hits joined.
//
// GYST-256 review: that is not everything Respond sends back. ToParam replays
// every block as the provider will see it, so each decoded string of that exact
// param (a tool input read after JSON unescaping, a thinking block, an id) is
// checked too, before any tool runs or another request goes out. A block the
// checks above did not look at therefore cannot be replayed.
func (a *Anthropic) checkReply(resp *anthropic.BetaMessage) error {
	if a.contentCheck == nil {
		return nil
	}
	if err := a.checkReplayed(resp.ToParam()); err != nil {
		return err
	}
	var text []string
	for _, block := range resp.Content {
		switch b := block.AsAny().(type) {
		case anthropic.BetaTextBlock:
			if err := a.contentCheck(b.Text); err != nil {
				return err
			}
			text = append(text, b.Text)
		case anthropic.BetaToolUseBlock:
			if err := a.contentCheck(b.JSON.Input.Raw()); err != nil {
				return err
			}
		}
	}
	return a.contentCheck(strings.TrimSpace(strings.Join(text, "\n\n")))
}

// checkReplayed runs the content check on every string in the param that will be
// sent back, decoded, including object keys.
func (a *Anthropic) checkReplayed(param anthropic.BetaMessageParam) error {
	raw, err := json.Marshal(param)
	if err != nil {
		return ErrUnavailable
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ErrUnavailable
	}
	var walk func(any) error
	walk = func(x any) error {
		switch t := x.(type) {
		case string:
			return a.contentCheck(t)
		case []any:
			for _, e := range t {
				if err := walk(e); err != nil {
					return err
				}
			}
		case map[string]any:
			for k, e := range t {
				if err := a.contentCheck(k); err != nil {
					return err
				}
				if err := walk(e); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(v)
}

func (a *Anthropic) Respond(ctx context.Context, req Request) (Response, error) {
	var out Response
	label := coachLabel
	if a.label != nil {
		label = *a.label
	}
	ctx = spendmeter.WithLabel(ctx, label)
	tools := make([]anthropic.BetaToolUnionParam, 0, len(req.Tools))
	byName := map[string]Tool{}
	for _, t := range req.Tools {
		props := t.Properties
		if props == nil {
			props = map[string]any{}
		}
		p := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: props, Required: t.Required},
		}
		tools = append(tools, anthropic.BetaToolUnionParam{OfTool: &p})
		byName[t.Name] = t
	}
	messages := make([]anthropic.BetaMessageParam, 0, len(req.History)+maxSteps*2)
	for _, m := range req.History {
		if m.Role == "assistant" {
			messages = append(messages, anthropic.BetaMessageParam{Role: anthropic.BetaMessageParamRoleAssistant, Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock(m.Text)}})
		} else {
			messages = append(messages, anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(m.Text)))
		}
	}
	for step := 0; step < maxSteps; step++ {
		params := anthropic.BetaMessageNewParams{
			Model:        a.model,
			MaxTokens:    4000,
			System:       []anthropic.BetaTextBlockParam{{Text: req.System}},
			Messages:     messages,
			Tools:        tools,
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow},
		}
		// Refusals on the default model are re-served by one named fallback, priced
		// by the meter. No other model, and no photo, carries a fallback.
		if a.model == DefaultAnthropicModel && !a.noFallback {
			params.Fallbacks = anthropic.BetaFallbacksParamUnion{OfBetaFallbackArray: []anthropic.BetaFallbackParam{{Model: namedFallbackModel}}}
			params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
		}
		resp, err := a.client.Beta.Messages.New(ctx, params)
		if err != nil {
			return Response{}, mapAnthropicError(err)
		}
		if resp.StopReason == anthropic.BetaStopReasonRefusal {
			return Response{}, ErrDeclined
		}
		// The Secretary's content check runs on the reply before any of it is sent
		// back, run or shown (GYST-256): a hit here costs no further request.
		if err := a.checkReply(resp); err != nil {
			a.noteRefusedInputs(ctx, resp)
			return Response{}, err
		}
		messages = append(messages, resp.ToParam())
		var text []string
		var results []anthropic.BetaContentBlockParamUnion
		for _, block := range resp.Content {
			switch b := block.AsAny().(type) {
			case anthropic.BetaTextBlock:
				text = append(text, b.Text)
			case anthropic.BetaToolUseBlock:
				tool, ok := byName[b.Name]
				if !ok {
					results = append(results, anthropic.NewBetaToolResultBlock(b.ID, `{"error":"unknown tool"}`, true))
					continue
				}
				out.ToolsUsed = append(out.ToolsUsed, b.Name)
				result, err := tool.Run(ctx, []byte(b.JSON.Input.Raw()))
				if err != nil {
					msg, _ := json.Marshal(map[string]string{"error": err.Error()})
					results = append(results, anthropic.NewBetaToolResultBlock(b.ID, string(msg), true))
					continue
				}
				results = append(results, anthropic.NewBetaToolResultBlock(b.ID, result, false))
			}
		}
		if resp.StopReason != anthropic.BetaStopReasonToolUse {
			out.Text = strings.TrimSpace(strings.Join(text, "\n\n"))
			if out.Text == "" {
				return Response{}, ErrUnavailable
			}
			return out, nil
		}
		messages = append(messages, anthropic.NewBetaUserMessage(results...))
	}
	return Response{}, ErrUnavailable
}

// creditFailure classifies the documented "money" responses from the status
// and body alone. It returns nil for every other response.
//   - 402 billing_error: the prepaid credit is exhausted.
//   - 400 invalid_request_error "You have reached your specified ... API usage
//     limits": the monthly spend limit Jay set in the Console.
//   - 429 with error.details.error_code enforced_spend_limit_reached: the tier
//     spend cap. An ordinary 429 is a rate limit and stays retryable.
//   - 400 invalid_request_error "Your credit balance is too low to access the
//     Anthropic API...": the prepaid balance is used up. Matched on status,
//     error type and message prefix together so no other 400 is relabelled.
//     The wording comes from the code and security reviewers of #245, quoting
//     Anthropic's API guidance; it is not on the errors page read 2026-11-18.
//
// Sources: platform.claude.com/docs/en/api/errors and api/rate-limits,
// read 2026-11-18. Prepaid-balance exhaustion has no separate documented shape.
func creditFailure(status int, body []byte) error {
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Details struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env) // a non-JSON body just matches nothing below
	switch {
	case status == http.StatusPaymentRequired || env.Error.Type == string(shared.ErrorTypeBillingError):
		return ErrCreditExhausted
	case status == http.StatusTooManyRequests && env.Error.Details.ErrorCode == "enforced_spend_limit_reached":
		return ErrSpendLimit
	case status == http.StatusBadRequest && env.Error.Type == "invalid_request_error" &&
		strings.HasPrefix(env.Error.Message, "You have reached your specified"):
		return ErrSpendLimit
	case status == http.StatusBadRequest && env.Error.Type == "invalid_request_error" &&
		strings.HasPrefix(env.Error.Message, "Your credit balance is too low"):
		return ErrCreditExhausted
	}
	return nil
}

// maxErrorProbe bounds how much of an error body is read to classify it;
// real error bodies are a few hundred bytes. The body is always handed on whole.
const maxErrorProbe = 1 << 20

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

type readCloser struct {
	io.Reader
	io.Closer
}

// noRetryOnCredit stops the SDK retrying a response that more waiting cannot
// fix. The SDK obeys x-should-retry before it looks at the status, so the
// header is set here, ahead of that decision, for every recognised 400, 402
// and 429. The body is restored for the SDK exactly as the server sent it: the
// bytes read, then the rest of the original, which is still the one closed. A
// read that fails part-way keeps failing, so the SDK sees the error, not a
// partial body.
func noRetryOnCredit(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err != nil || res == nil {
		return res, err
	}
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusTooManyRequests:
	default:
		return res, nil
	}
	if res.Body == nil {
		return res, nil
	}
	b, readErr := io.ReadAll(io.LimitReader(res.Body, maxErrorProbe))
	var rest io.Reader = res.Body
	if readErr != nil {
		rest = failingReader{readErr}
	}
	res.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(b), rest), Closer: res.Body}
	if readErr == nil && (res.StatusCode == http.StatusPaymentRequired || creditFailure(res.StatusCode, b) != nil) {
		res.Header.Set("x-should-retry", "false")
	}
	return res, nil
}

// mapAnthropicError keeps vendor detail (which may echo request content) out
// of the page and the logs.
func mapAnthropicError(err error) error {
	if s := spendRefusal(err); s != nil {
		return s
	}
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		if known := creditFailure(apiErr.StatusCode, []byte(apiErr.RawJSON())); known != nil {
			return known
		}
		switch apiErr.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return ErrNotConfigured
		case http.StatusTooManyRequests, 529:
			return ErrBusy
		}
	}
	return ErrUnavailable
}
