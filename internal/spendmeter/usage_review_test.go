package spendmeter

import (
	"encoding/json"
	"testing"
)

// GYST-199 review (code p8 #5, security p5 #2 and #3): usage is read as a
// whole. A missing field is not zero, a bad count never reaches arithmetic,
// and one incomplete or contradictory entry keeps the row at its worst case.
func priceReply(t *testing.T, requestModel string, fallback bool, reply string) (costResult, priceStatus) {
	t.Helper()
	var r struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal([]byte(reply), &r)
	u, ok := parseUsage([]byte(reply))
	if !ok {
		return costResult{}, priceUnpriced
	}
	return usageCost(u, requestModel, fallback)
}

func TestUsageReadingIsValidatedAsAWhole(t *testing.T) {
	const s55 = "claude-sonnet-5-5"
	cases := []struct {
		name  string
		model string
		reply string
		cost  int64 // expected micro-USD when priced
		st    priceStatus
	}{
		{"plain reading", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2}}`, 30, priceOK},
		{"missing output is not zero", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5}}`, 0, priceUnpriced},
		{"null output is not zero", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":null}}`, 0, priceUnpriced},
		{"negative output cannot cancel a charge", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":-1}}`, 0, priceUnpriced},
		{"fractional count", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5.5,"output_tokens":1}}`, 0, priceUnpriced},
		{"count in exponent form", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5e0,"output_tokens":1}}`, 0, priceUnpriced},
		{"count that would overflow", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":9223372036854775807,"output_tokens":9223372036854775807}}`, 0, priceUnpriced},
		{"count above the cap", s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":100000001,"output_tokens":1}}`, 0, priceUnpriced},
		{"server tool use beside a valid iteration",
			s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"server_tool_use":{"web_search_requests":1},"iterations":[{"type":"message","input_tokens":5,"output_tokens":2}]}}`, 0, priceUnpriced},
		{"iteration missing output beside a valid one",
			s55, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2,"iterations":[{"type":"message","input_tokens":5,"output_tokens":2},{"type":"message","input_tokens":5}]}}`, 0, priceUnpriced},
		{"iteration with a server tool",
			s55, `{"model":"claude-sonnet-5-5","usage":{"iterations":[{"type":"message","input_tokens":5,"output_tokens":2,"server_tool_use":{"web_search_requests":2}}]}}`, 0, priceUnpriced},
		{"top-level geo is inherited by an iteration without one",
			s55, `{"model":"claude-sonnet-5-5","usage":{"inference_geo":"us","iterations":[{"type":"message","input_tokens":5,"output_tokens":2}]}}`, 33, priceOK},
		{"an iteration's own global geo wins over the top level",
			s55, `{"model":"claude-sonnet-5-5","usage":{"inference_geo":"us","iterations":[{"type":"message","inference_geo":"global","input_tokens":5,"output_tokens":2}]}}`, 30, priceOK},
		{"mixed models in iterations each at their own price",
			s55, `{"model":"claude-sonnet-5-5","usage":{"iterations":[{"type":"message","model":"claude-sonnet-5-5","input_tokens":5,"output_tokens":2},{"type":"message","model":"claude-sonnet-5","input_tokens":10,"output_tokens":1}]}}`, 30 + 30, priceOK},
		{"an unpriced model among iterations",
			s55, `{"model":"claude-sonnet-5-5","usage":{"iterations":[{"type":"message","input_tokens":5,"output_tokens":2},{"type":"message","model":"claude-opus-5-5","input_tokens":1,"output_tokens":1}]}}`, 0, priceUnpriced},
	}
	for _, c := range cases {
		res, st := priceReply(t, c.model, true, c.reply)
		if st != c.st || (st == priceOK && res.cost != c.cost) {
			t.Errorf("%s: cost %d status %d, want cost %d status %d", c.name, res.cost, st, c.cost, c.st)
		}
	}
}

// OpenAI reports cached tokens inside input_tokens. 1000 in, 500 of them
// cached, 0 out: 500 at 2.00 + 500 at 0.10 USD per MTok = 1050 micro-USD.
func TestOpenAICachedInputIsSplitOutAndBilledAtTheCachedRate(t *testing.T) {
	reply := `{"model":"gpt-6.1-sol","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":500},"output_tokens":0}}`
	res, st := priceReply(t, "gpt-6.1-sol", false, reply)
	if st != priceOK || res.cost != 1050 {
		t.Fatalf("cost %d status %d, want 1050 and priced", res.cost, st)
	}
	if res.tokens.in != 1000 || res.tokens.cacheRead != 500 {
		t.Fatalf("tokens in %d cache read %d, want 1000 in total and 500 cached", res.tokens.in, res.tokens.cacheRead)
	}
	over := `{"model":"gpt-6.1-sol","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":11},"output_tokens":1}}`
	if _, st := priceReply(t, "gpt-6.1-sol", false, over); st != priceUnpriced {
		t.Fatalf("cached above input: status %d, want unpriced", st)
	}
	// Reservations stay worst case: no cache discount in the bound.
	body := []byte(`{"model":"gpt-6.1-sol","max_output_tokens":100,"store":false,"input":[{"role":"user","content":"hi"}]}`)
	if a, err := Bound(body); err != nil || a <= 0 {
		t.Fatalf("bound %d err %v", a, err)
	}
}
