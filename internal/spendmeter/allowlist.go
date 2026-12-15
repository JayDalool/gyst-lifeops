package spendmeter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
)

// The transport sends only requests it can describe exactly. Every object in
// the body has an exact list of allowed keys, every block and tool has an exact
// list of allowed types, and the few fields that steer billing (stream, speed,
// inference_geo, service_tier, cache_control, server tools, fallbacks) are
// either absent from the lists, so refused, or pinned to one value. A request
// outside the lists is refused with ErrNotRecognised and nothing is sent.

// node describes what one JSON value may be.
type node struct {
	keys   map[string]*node // object: the only allowed keys
	disc   map[string]*node // object chosen by its "type" value
	arr    *node            // array of this element
	enum   []string         // string: one of these
	str    bool             // any string
	num    bool             // any number
	flag   bool             // any bool
	only   *bool            // bool pinned to this value
	free   bool             // any JSON value (a schema or a tool input subtree)
	alt    []*node          // any one of these
	maxLen int              // array length cap when > 0
	minLen int              // array length floor when > 0
	must   []string         // object: keys that have to be present
}

func obj(keys map[string]*node) *node { return &node{keys: keys} }
func arrOf(n *node) *node             { return &node{arr: n} }
func enumOf(v ...string) *node        { return &node{enum: v} }
func oneOf(n ...*node) *node          { return &node{alt: n} }
func typed(d map[string]*node) *node  { return &node{disc: d} }
func pinned(b bool) *node             { return &node{only: &b} }
func capped(n *node, max int) *node   { n.maxLen = max; return n }
func exactly(n *node, count int) *node {
	n.maxLen, n.minLen = count, count
	return n
}
func requiring(n *node, keys ...string) *node { n.must = keys; return n }
func anyStr() *node                           { return &node{str: true} }
func anyNum() *node                           { return &node{num: true} }
func anyBool() *node                          { return &node{flag: true} }
func anyJSON() *node                          { return &node{free: true} }
func block(kv map[string]*node) *node         { return obj(kv) }
func withType(t string, kv map[string]*node) *node {
	kv["type"] = enumOf(t)
	return obj(kv)
}

// Model ids the request may name are checked against the price table later;
// the fallback is pinned here.
const sonnet55 = "claude-sonnet-5-5"

// Each call site has its own exact body (GYST-199 review p8 #4): Coach chat
// (Anthropic on the beta route, OpenAI without "text") and the meal photo
// (Anthropic on the plain route, OpenAI with "text"). A key, block or tool
// that one site sends is not allowed at the other.
var (
	anthropicTextBlock  = withType("text", map[string]*node{"text": anyStr()})
	anthropicImageBlock = withType("image", map[string]*node{"source": requiring(obj(map[string]*node{
		"type": enumOf("base64"), "media_type": enumOf("image/jpeg", "image/png", "image/webp", "image/gif"), "data": anyStr(),
	}), "type", "media_type", "data")})
	// Blocks of the Coach tool loop: its own text, the model's tool calls and
	// replayed turns, and the echoed fallback marker. No images.
	anthropicChatBlocks = typed(map[string]*node{
		"text": anthropicTextBlock,
		"tool_use": withType("tool_use", map[string]*node{
			"id": anyStr(), "name": anyStr(), "input": anyJSON(),
			"caller": obj(map[string]*node{"type": enumOf("direct")}),
		}),
		"tool_result": withType("tool_result", map[string]*node{
			"tool_use_id": anyStr(), "is_error": anyBool(),
			"content": oneOf(anyStr(), arrOf(anthropicTextBlock)),
		}),
		"thinking":          withType("thinking", map[string]*node{"thinking": anyStr(), "signature": anyStr()}),
		"redacted_thinking": withType("redacted_thinking", map[string]*node{"data": anyStr()}),
		"fallback": withType("fallback", map[string]*node{
			"from":    obj(map[string]*node{"model": anyStr()}),
			"to":      obj(map[string]*node{"model": anyStr()}),
			"trigger": anyJSON(),
		}),
	})
	anthropicPhotoBlocks = typed(map[string]*node{"text": anthropicTextBlock, "image": anthropicImageBlock})

	anthropicChatBody = requiring(obj(map[string]*node{
		"model":      anyStr(),
		"max_tokens": anyNum(),
		"system":     oneOf(anyStr(), arrOf(anthropicTextBlock)),
		"messages": arrOf(obj(map[string]*node{
			"role":    enumOf("user", "assistant"),
			"content": oneOf(anyStr(), arrOf(anthropicChatBlocks)),
		})),
		// Only custom (client) tools. A server tool has its own type string and
		// is refused because "type" may only be "custom".
		"tools": arrOf(obj(map[string]*node{
			"type": enumOf("custom"), "name": anyStr(), "description": anyStr(),
			"input_schema": obj(map[string]*node{"type": enumOf("object"), "properties": anyJSON(), "required": arrOf(anyStr())}),
		})),
		"output_config": obj(map[string]*node{"effort": enumOf("low")}),
		// The one named fallback: exactly one entry, with its model, nothing
		// else. Checked again against the request model and route.
		"fallbacks": exactly(arrOf(requiring(obj(map[string]*node{"model": enumOf("claude-sonnet-5")}), "model")), 1),
	}), "model", "max_tokens", "messages")
	anthropicPhotoBody = requiring(obj(map[string]*node{
		"model":      anyStr(),
		"max_tokens": anyNum(),
		"system":     oneOf(anyStr(), arrOf(anthropicTextBlock)),
		"messages": arrOf(obj(map[string]*node{
			"role":    enumOf("user"),
			"content": oneOf(anyStr(), arrOf(anthropicPhotoBlocks)),
		})),
		"output_config": obj(map[string]*node{
			"effort": enumOf("low"),
			"format": requiring(obj(map[string]*node{"type": enumOf("json_schema"), "schema": anyJSON()}), "type", "schema"),
		}),
	}), "model", "max_tokens", "messages")

	openAITextContent = obj(map[string]*node{
		"type": enumOf("input_text", "output_text", "refusal"),
		"text": anyStr(), "annotations": anyJSON(), "logprobs": anyJSON(), "refusal": anyStr(),
	})
	openAIPhotoContent = obj(map[string]*node{
		"type": enumOf("input_text", "input_image"),
		"text": anyStr(), "image_url": anyStr(), "detail": enumOf("high"),
	})
	// Input items are either a plain {role, content} message or an output item
	// echoed back by the stateless tool loop.
	openAIChatItem = oneOf(
		obj(map[string]*node{"role": enumOf("user", "assistant"), "content": oneOf(anyStr(), arrOf(openAITextContent))}),
		typed(map[string]*node{
			"message": withType("message", map[string]*node{
				"id": anyStr(), "status": anyStr(), "role": enumOf("assistant"), "content": arrOf(openAITextContent),
			}),
			"reasoning": withType("reasoning", map[string]*node{
				"id": anyStr(), "encrypted_content": anyStr(), "summary": anyJSON(), "status": anyStr(),
			}),
			"function_call": withType("function_call", map[string]*node{
				"id": anyStr(), "call_id": anyStr(), "name": anyStr(), "arguments": anyStr(), "status": anyStr(),
			}),
			"function_call_output": withType("function_call_output", map[string]*node{
				"call_id": anyStr(), "output": anyStr(),
			}),
		}),
	)
	openAIChatBody = requiring(obj(map[string]*node{
		"model":             anyStr(),
		"instructions":      anyStr(),
		"input":             arrOf(openAIChatItem),
		"reasoning":         obj(map[string]*node{"effort": enumOf("low")}),
		"max_output_tokens": anyNum(),
		"store":             pinned(false),
		"include":           arrOf(enumOf("reasoning.encrypted_content")),
		"tools": arrOf(obj(map[string]*node{
			"type": enumOf("function"), "name": anyStr(), "description": anyStr(), "parameters": anyJSON(), "strict": anyBool(),
		})),
	}), "model", "input", "max_output_tokens", "store")
	openAIPhotoBody = requiring(obj(map[string]*node{
		"model":        anyStr(),
		"instructions": anyStr(),
		"input": exactly(arrOf(obj(map[string]*node{
			"role": enumOf("user"), "content": arrOf(openAIPhotoContent),
		})), 1),
		"reasoning":         obj(map[string]*node{"effort": enumOf("low")}),
		"max_output_tokens": anyNum(),
		"store":             pinned(false),
		"text": requiring(obj(map[string]*node{"format": requiring(obj(map[string]*node{
			"type": enumOf("json_schema"), "name": anyStr(), "strict": anyBool(), "schema": anyJSON(),
		}), "type", "schema")}), "format"),
	}), "model", "input", "max_output_tokens", "store", "text")
)

// check validates v against n. path names the place in a refusal; it holds key
// names only, never values.
func (n *node) check(v any, path string) error {
	if n.free {
		return nil
	}
	if len(n.alt) > 0 {
		var first error
		for _, a := range n.alt {
			err := a.check(v, path)
			if err == nil {
				return nil
			}
			if first == nil {
				first = err
			}
		}
		return first
	}
	switch t := v.(type) {
	case map[string]any:
		if n.keys == nil && n.disc == nil {
			return fmt.Errorf("%s: unexpected object", path)
		}
		keys := n.keys
		if n.disc != nil {
			typ, _ := t["type"].(string)
			d, ok := n.disc[typ]
			if !ok {
				return fmt.Errorf("%s: type %q is not allowed", path, typ)
			}
			return d.check(v, path)
		}
		for _, k := range n.must {
			if _, ok := t[k]; !ok {
				return fmt.Errorf("%s: key %q is missing", path, k)
			}
		}
		for _, k := range sortedKeys(t) {
			child, ok := keys[k]
			if !ok {
				return fmt.Errorf("%s: key %q is not allowed", path, k)
			}
			if err := child.check(t[k], path+"."+k); err != nil {
				return err
			}
		}
	case []any:
		if n.arr == nil {
			return fmt.Errorf("%s: unexpected array", path)
		}
		if n.maxLen > 0 && len(t) > n.maxLen {
			return fmt.Errorf("%s: too many entries", path)
		}
		if n.minLen > 0 && len(t) < n.minLen {
			return fmt.Errorf("%s: too few entries", path)
		}
		for i, e := range t {
			if err := n.arr.check(e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case string:
		if n.enum != nil {
			for _, e := range n.enum {
				if e == t {
					return nil
				}
			}
			return fmt.Errorf("%s: value is not allowed", path)
		}
		if !n.str {
			return fmt.Errorf("%s: unexpected string", path)
		}
	case float64:
		if !n.num {
			return fmt.Errorf("%s: unexpected number", path)
		}
	case bool:
		if n.only != nil && *n.only != t {
			return fmt.Errorf("%s: value is not allowed", path)
		}
		if !n.flag && n.only == nil {
			return fmt.Errorf("%s: unexpected boolean", path)
		}
	default:
		return fmt.Errorf("%s: unexpected value", path)
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// validateBody refuses any body outside the exact list for its call site.
func validateBody(provider, query string, body []byte) error {
	if err := rejectDuplicateKeys(body); err != nil {
		return fmt.Errorf("%w: %v", ErrNotRecognised, err)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("%w: body is not JSON", ErrNotRecognised)
	}
	root, ok := doc.(map[string]any)
	if !ok {
		return fmt.Errorf("%w: body is not an object", ErrNotRecognised)
	}
	var spec *node
	switch provider {
	case "anthropic":
		// Chat is the beta route, the photo the plain one.
		spec = anthropicPhotoBody
		if query == "beta=true" {
			spec = anthropicChatBody
		}
	case "openai":
		// The photo is the only OpenAI body with structured output ("text").
		spec = openAIChatBody
		if _, has := root["text"]; has {
			spec = openAIPhotoBody
		}
	default:
		return fmt.Errorf("%w: unknown provider", ErrNotRecognised)
	}
	if err := spec.check(root, "body"); err != nil {
		return fmt.Errorf("%w: %v", ErrNotRecognised, err)
	}
	limitKey := "max_tokens"
	if provider == "openai" {
		limitKey = "max_output_tokens"
	}
	// A whole number: a fractional limit would be truncated later and priced low.
	if mt, ok := root[limitKey].(float64); !ok || mt != math.Trunc(mt) || mt < 1 || mt > maxAllowedTokens {
		return fmt.Errorf("%w: %s is out of range", ErrNotRecognised, limitKey)
	}
	if provider == "anthropic" {
		// The fallback is named for claude-sonnet-5-5 chat only, on the beta route.
		if _, has := root["fallbacks"]; has && (root["model"] != sonnet55 || query != "beta=true") {
			return fmt.Errorf("%w: a fallback is not allowed here", ErrNotRecognised)
		}
	} else {
		// pinned(false) only rejects store:true; the key must also be present,
		// or OpenAI would keep the default and store the response.
		if v, has := root["store"]; !has || v != false {
			return fmt.Errorf("%w: store must be false", ErrNotRecognised)
		}
	}
	return nil
}

// rejectDuplicateKeys refuses an object that names a key twice. The decoder
// into a map keeps the last one, but the wire bytes keep both, and the provider
// may read the first: what was checked would not be what is sent.
func rejectDuplicateKeys(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	type frame struct {
		object bool
		seen   map[string]bool
		expect bool // object: the next string token is a key
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("body is not JSON")
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{':
				stack = append(stack, frame{object: true, seen: map[string]bool{}, expect: true})
			case '[':
				stack = append(stack, frame{})
			default:
				stack = stack[:len(stack)-1]
				if n := len(stack); n > 0 && stack[n-1].object {
					stack[n-1].expect = true
				}
			}
			continue
		}
		if n := len(stack); n > 0 && stack[n-1].object {
			f := &stack[n-1]
			if f.expect {
				key, _ := tok.(string)
				if f.seen[key] {
					return fmt.Errorf("body repeats a key")
				}
				f.seen[key] = true
				f.expect = false
			} else {
				f.expect = true
			}
		}
	}
}

// maxAllowedTokens is the highest max_tokens any GYST call asks for.
const maxAllowedTokens = 4000
