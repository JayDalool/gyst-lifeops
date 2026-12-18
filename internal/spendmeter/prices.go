// Package spendmeter caps what GYST spends on AI (GYST-199, Issue #348).
//
// Every AI send leaves through Meter, an http.RoundTripper that refuses any
// request it does not recognise, reserves the worst case in the ledger before
// the request goes out, and settles the row once the reply is read. The ledger
// is one SQLite table (ai_spend_ledger); counted spend is computed from it.
package spendmeter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// Money is held in micro-USD (1 USD = 1,000,000) as int64 so sums never drift.
const (
	WarningMicro   int64 = 15_000_000
	OperatingMicro int64 = 20_000_000
	HardCapMicro   int64 = 30_000_000

	maxInputBytes      = 200_000
	imageTokens        = 4784
	replayedTurnTokens = 4000
	fixedMarginTokens  = 2048
	cacheWriteMult     = 2 // highest input-side multiplier (1-hour cache write), reservations only
	geoNum, geoDen     = 11, 10
)

// Price is micro-USD per million tokens: $15 per MTok is 15_000_000.
// One token then costs Price/1e6 micro-USD.
//
// Every row is copied from a published page on the date given in its source
// comment. A model with no row is refused (ErrNoPrice), so a model that is not
// priced here fails closed rather than going out unmetered.
type Price struct {
	// Provider is the API the model is sold on ("anthropic" or "openai"). A
	// request is priced only when its model belongs to the provider it is sent
	// to (GYST-199 review r2 p8 #4).
	Provider         string
	InPerMTok        int64
	OutPerMTok       int64
	CacheReadPerMTok int64 // settlement only; the reservation takes no cache discount
	// CachedInInput is true when the provider counts cached tokens inside
	// input_tokens (OpenAI), so settlement splits them out and bills them at
	// CacheReadPerMTok. Anthropic reports cache reads apart from input_tokens.
	CachedInInput bool
}

var prices = map[string]Price{
	// Anthropic, base input and output, https://platform.claude.com/docs/en/about-claude/pricing
	// checked 2026-12-13. Cache writes are bounded at the 1h rate (2x input).
	// Cache reads: the Anthropic models page, https://platform.claude.com/docs/en/models/overview
	// (checked 2026-12-13), lists them at 5% of input for Opus 5.5 and Sonnet 5.5
	// (0.20 and 0.10 USD per MTok) and 10% for Sonnet 5 (0.20). The reservation
	// before each call never takes a cache discount (see boundFor).
	// Opus 5.5 source: the Anthropic models page, https://platform.claude.com/docs/en/models/overview,
	// checked 2026-12-13: input 4, output 20, cache reads 5% of input = 0.20 USD
	// per MTok. The plan lists cache reads at 0.20 (read 2026-11-30).
	"claude-opus-5-5": {Provider: "anthropic", InPerMTok: 4_000_000, OutPerMTok: 20_000_000, CacheReadPerMTok: 200_000},
	// Sonnet 5.5 source: the same page, checked 2026-12-13: input 2, output 10,
	// cache reads 5% of input = 0.10. The plan lists 0.10 (read 2026-11-30).
	"claude-sonnet-5-5": {Provider: "anthropic", InPerMTok: 2_000_000, OutPerMTok: 10_000_000, CacheReadPerMTok: 100_000},
	"claude-sonnet-5":   {Provider: "anthropic", InPerMTok: 2_000_000, OutPerMTok: 10_000_000, CacheReadPerMTok: 200_000},
	// OpenAI, standard text tier, short context (<=272K input),
	// https://developers.openai.com/api/docs/pricing checked 2026-12-13.
	// Cached input is 0.10 USD per MTok, the accepted plan schedule (2/0.10/10;
	// GYST-199 review p5 #3 found the code at 0.20, which disagreed with it).
	"gpt-6.1-sol": {Provider: "openai", InPerMTok: 2_000_000, OutPerMTok: 10_000_000, CacheReadPerMTok: 100_000, CachedInInput: true},
	// gpt-5.6-sol has no row: its published price ended 2026-11-30 and no dated
	// price replaced it, so it is refused with the "no verified price" sentence
	// until a dated row is added here (plan Q5).
}

// PriceDate is the day every row above was read from the published pages, and
// PriceRev counts changes to the table. Both are written on each ledger row so
// a figure can be traced to the prices it used. Change PriceRev (and the date)
// with any change to a row.
const (
	PriceDate = "2026-12-13"
	PriceRev  = 2
)

// fallbackModel is the named fallback priced in when a request carries a
// fallbacks block, since the API may re-serve a refusal on it.
const fallbackModel = "claude-sonnet-5"

// Cache-write multipliers by duration, hundredths of the input price, for
// settling what a reply reports (Anthropic pricing page, checked 2026-12-13:
// 5-minute writes 1.25x, 1-hour writes 2x input). The reservation keeps the
// higher one.
const (
	cacheWrite5mHundredths = 125
	cacheWrite1hHundredths = 200
)

// ceilDiv returns ceil(a/b) for non-negative a and b > 0.
func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

// tokenCost is the micro-USD cost of tokens at a per-MTok price, rounded up.
func tokenCost(tokens, perMTok int64) int64 { return ceilDiv(tokens*perMTok, 1_000_000) }

// requestShape is what the bound needs from one request body.
type requestShape struct {
	model     string
	maxTokens int64
	inBytes   int64 // body bytes without image base64, plus schema bytes again
	images    int64
	turns     int64 // replayed assistant turns
	fallback  bool
}

// shapeOf reads the request body. It refuses bodies it cannot parse, a missing
// model or max_tokens, and bodies over the input cap once image data is removed.
func shapeOf(body []byte) (requestShape, error) {
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return requestShape{}, fmt.Errorf("%w: body is not JSON", ErrNotRecognised)
	}
	root, ok := doc.(map[string]any)
	if !ok {
		return requestShape{}, fmt.Errorf("%w: body is not an object", ErrNotRecognised)
	}
	var s requestShape
	s.model, _ = root["model"].(string)
	if mt, ok := numberField(root, "max_tokens"); ok {
		s.maxTokens = mt
	} else if mt, ok := numberField(root, "max_output_tokens"); ok {
		s.maxTokens = mt
	}
	if s.maxTokens <= 0 {
		return requestShape{}, fmt.Errorf("%w: max_tokens is missing", ErrNotRecognised)
	}
	if s.model == "" {
		return requestShape{}, fmt.Errorf("%w: model is missing", ErrNotRecognised)
	}
	s.fallback = root["fallbacks"] != nil

	var imageB64 int64
	s.images, imageB64 = countImages(root)
	if msgs, ok := root["messages"].([]any); ok {
		for _, m := range msgs {
			if obj, ok := m.(map[string]any); ok && obj["role"] == "assistant" {
				s.turns++
			}
		}
	}
	// Schemas are billed as input twice over in the bound: the custom tools and
	// a structured-output schema (Anthropic output_config.format.schema, OpenAI
	// text.format.schema). The body already holds each once; add them again.
	var schema int64
	for _, sub := range [][]string{{"tools"}, {"output_config", "format", "schema"}, {"text", "format", "schema"}} {
		v, ok := lookup(root, sub...)
		if !ok {
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return requestShape{}, fmt.Errorf("%w: schema", ErrNotRecognised)
		}
		schema += int64(len(raw))
	}
	afterImages := int64(len(body)) - imageB64
	if afterImages > maxInputBytes {
		return requestShape{}, ErrTooLarge
	}
	s.inBytes = afterImages + schema
	return s, nil
}

// lookup follows keys through nested objects.
func lookup(v any, keys ...string) (any, bool) {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[k]; !ok {
			return nil, false
		}
	}
	return v, true
}

func numberField(m map[string]any, key string) (int64, bool) {
	f, ok := m[key].(float64)
	if !ok || f != math.Trunc(f) || f > math.MaxInt32 || f < math.MinInt32 {
		return 0, false
	}
	return int64(f), true
}

// countImages counts the real image blocks of a body and the bytes of their
// data strings. Only a content block of a message (Anthropic messages[].content[]
// with type "image", OpenAI input[].content[] with type "input_image") is an
// image: an object in a tool's input or a schema that merely has image-shaped
// keys is text, so it is not subtracted from the input bytes (review p8 #3).
func countImages(root map[string]any) (count, b64 int64) {
	for _, list := range []string{"messages", "input"} {
		items, _ := root[list].([]any)
		for _, it := range items {
			msg, _ := it.(map[string]any)
			blocks, _ := msg["content"].([]any)
			for _, bl := range blocks {
				blk, _ := bl.(map[string]any)
				switch blk["type"] {
				case "image":
					if src, ok := blk["source"].(map[string]any); ok && src["type"] == "base64" {
						if data, ok := src["data"].(string); ok {
							count++
							b64 += int64(len(data))
						}
					}
				case "input_image":
					// OpenAI photo blocks carry the image as a data URL in image_url.
					if url, ok := blk["image_url"].(string); ok {
						count++
						b64 += int64(len(url))
					}
				}
			}
		}
	}
	return count, b64
}

// boundFor is the worst-case cost of one request at one model's prices: input
// tokens at the highest input-side price, max_tokens at the output price, plus
// 10% for geo routing.
func boundFor(s requestShape, p Price) int64 {
	inTokens := s.inBytes + s.images*imageTokens + s.turns*replayedTurnTokens + fixedMarginTokens
	cost := tokenCost(inTokens*cacheWriteMult, p.InPerMTok) + tokenCost(s.maxTokens, p.OutPerMTok)
	return ceilDiv(cost*geoNum, geoDen)
}

// Bound returns the reserved amount, in micro-USD, for one request body.
func Bound(body []byte) (int64, error) {
	s, err := shapeOf(body)
	if err != nil {
		return 0, err
	}
	p, ok := prices[s.model]
	if !ok {
		return 0, fmt.Errorf("%w: %s", ErrNoPrice, s.model)
	}
	total := boundFor(s, p)
	if s.fallback {
		fp, ok := prices[fallbackModel]
		if !ok {
			return 0, fmt.Errorf("%w: %s", ErrNoPrice, fallbackModel)
		}
		total += boundFor(s, fp)
	}
	return total, nil
}

// Typed refusals. The transport returns these before any bytes leave, so a
// caller can tell a spend refusal from a provider failure with errors.Is.
var (
	ErrNotRecognised  = errors.New("spendmeter: request is not a recognised AI call")
	ErrNoLabel        = errors.New("spendmeter: request has no agent, task and class label")
	ErrNoPrice        = errors.New("spendmeter: no price for this model")
	ErrTooLarge       = errors.New("spendmeter: request body is over the input cap")
	ErrPaused         = errors.New("spendmeter: AI is paused until an unclear charge is corrected")
	ErrOperatingLimit = errors.New("spendmeter: the AI operating limit for this month is reached")
	ErrHardCap        = errors.New("spendmeter: the AI hard cap for this month is reached")
	// ErrOperatingRoom and ErrHardRoom mean the line is not reached yet, but
	// this one request would pass it: a smaller request can still go. They wrap
	// the line errors, so callers that only ask "refused by a line" still match.
	ErrOperatingRoom = fmt.Errorf("%w: this request is larger than the room left", ErrOperatingLimit)
	ErrHardRoom      = fmt.Errorf("%w: this request is larger than the room left", ErrHardCap)
	ErrNotWired      = errors.New("spendmeter: no meter is wired; AI calls are refused")
	ErrResponseRead  = errors.New("spendmeter: the provider reply could not be read")
	// ErrLedgerUnreadable is returned when the ledger cannot be read or locked
	// (closed, locked, missing or corrupt). Nothing is sent.
	ErrLedgerUnreadable = errors.New("spendmeter: the spending ledger could not be read")
)
