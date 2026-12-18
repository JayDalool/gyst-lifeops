package spendmeter

import (
	"fmt"
	"strings"
	"testing"
)

// GYST-199 review (code p8 #3): the structured-output schema is billed input
// and was missing from the bound.
func TestBoundCountsTheStructuredOutputSchemaAgain(t *testing.T) {
	plain := []byte(`{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	schema := strings.Repeat("a", 3000)
	withSchema := []byte(fmt.Sprintf(`{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","description":%q}}}}`, schema))
	a, err := Bound(plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Bound(withSchema)
	if err != nil {
		t.Fatal(err)
	}
	// The schema's JSON appears once in the body and once more as the surcharge,
	// so the bound grows by at least two copies of it at the input price.
	rawSchema := fmt.Sprintf(`{"description":%q,"type":"object"}`, schema)
	if min := tokenCost(2*int64(len(rawSchema))*cacheWriteMult, 2_000_000); b < a+min {
		t.Fatalf("bound with a schema %d, without %d: the schema is not counted twice (want at least %d more)", b, a, min)
	}
}

// An object inside a tool's input that merely looks like an image block is
// text: it must not be subtracted from the input bytes.
func TestImageShapedKeysInToolInputAreNotSubtracted(t *testing.T) {
	data := strings.Repeat("A", 40_000)
	fake := fmt.Sprintf(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}`, data)
	neutral := fmt.Sprintf(`{"type":"text","source":{"type":"base64","media_type":"image/png","data":%q}}`, data)
	build := func(input string) []byte {
		return []byte(fmt.Sprintf(`{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"x","input":%s}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`, input))
	}
	sFake, err := shapeOf(build(fake))
	if err != nil {
		t.Fatal(err)
	}
	sNeutral, err := shapeOf(build(neutral))
	if err != nil {
		t.Fatal(err)
	}
	if sFake.images != 0 || sFake.inBytes < sNeutral.inBytes-10 {
		t.Fatalf("image-shaped tool input: images %d, bytes %d vs %d for the same text: base64 was subtracted", sFake.images, sFake.inBytes, sNeutral.inBytes)
	}
	// A real image block still leaves the byte count and counts per image.
	real := []byte(fmt.Sprintf(`{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}]}`, data))
	sReal, err := shapeOf(real)
	if err != nil {
		t.Fatal(err)
	}
	if sReal.images != 1 || sReal.inBytes > 1000 {
		t.Fatalf("real image block: images %d bytes %d, want 1 image and its base64 removed", sReal.images, sReal.inBytes)
	}
}

// An independent bill for one request, written without the package's own
// constants: every byte of the body outside image data is at most one token,
// schemas are billed twice, each image is at most 4784 tokens, each replayed
// assistant turn at most 4000, plus 2048 of provider prompt. Input is priced as
// a 1-hour cache write (2x), output at max_tokens, everything x1.1 for geo.
func oracleBill(body []byte, imageBytes, schemaBytes, images, assistantTurns, maxTokens, inPerMTok, outPerMTok int64) int64 {
	tokens := (int64(len(body))-imageBytes+schemaBytes)*1 + images*4784 + assistantTurns*4000 + 2048
	micro := func(tok, per int64) float64 { return float64(tok) * float64(per) / 1e6 }
	cost := micro(tokens*2, inPerMTok) + micro(maxTokens, outPerMTok)
	return int64(cost*1.1) + 1
}

func TestBoundIsNotBelowAnIndependentBill(t *testing.T) {
	data := strings.Repeat("B", 20_000)
	body := []byte(fmt.Sprintf(`{"model":"claude-sonnet-5-5","max_tokens":4000,"system":"s","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":%q}}]}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"a":{"type":"string"}}}}}}`, data))
	schema := int64(len(`{"properties":{"a":{"type":"string"}},"type":"object"}`))
	got, err := Bound(body)
	if err != nil {
		t.Fatal(err)
	}
	want := oracleBill(body, int64(len(data)), schema, 1, 0, 4000, 2_000_000, 10_000_000)
	if got < want {
		t.Fatalf("bound %d is below the independent bill %d", got, want)
	}
}
