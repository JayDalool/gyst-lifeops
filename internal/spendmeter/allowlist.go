package spendmeter

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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
}

func obj(keys map[string]*node) *node { return &node{keys: keys} }
func arrOf(n *node) *node             { return &node{arr: n} }
func enumOf(v ...string) *node        { return &node{enum: v} }
func oneOf(n ...*node) *node          { return &node{alt: n} }
func typed(d map[string]*node) *node  { return &node{disc: d} }
func pinned(b bool) *node             { return &node{only: &b} }
func capped(n *node, max int) *node   { n.maxLen = max; return n }
func anyStr() *node                   { return &node{str: true} }
func anyNum() *node                   { return &node{num: true} }
func anyBool() *node                  { return &node{flag: true} }
func anyJSON() *node                  { return &node{free: true} }
func block(kv map[string]*node) *node { return obj(kv) }
func withType(t string, kv map[string]*node) *node {
	kv["type"] = enumOf(t)
	return obj(kv)
}

// Model ids the request may name are checked against the price table later;
// the fallback is pinned here.
const sonnet55 = "claude-sonnet-5-5"

var (
	anthropicTextBlock = withType("text", map[string]*node{"text": anyStr()})
	anthropicBlocks    = typed(map[string]*node{
		"text": anthropicTextBlock,
		"image": withType("image", map[string]*node{"source": obj(map[string]*node{
			"type": enumOf("base64"), "media_type": enumOf("image/jpeg", "image/png", "image/webp", "image/gif"), "data": anyStr(),
		})}),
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
	anthropicBody = obj(map[string]*node{
		"model":      anyStr(),
		"max_tokens": anyNum(),
		"system":     oneOf(anyStr(), arrOf(anthropicTextBlock)),
		"messages": arrOf(obj(map[string]*node{
			"role":    enumOf("user", "assistant"),
			"content": oneOf(anyStr(), arrOf(anthropicBlocks)),
		})),
		// Only custom (client) tools. A server tool has its own type string and
		// is refused because "type" may only be "custom".
		"tools": arrOf(obj(map[string]*node{
			"type": enumOf("custom"), "name": anyStr(), "description": anyStr(),
			"input_schema": obj(map[string]*node{"type": enumOf("object"), "properties": anyJSON(), "required": arrOf(anyStr())}),
		})),
		"output_config": obj(map[string]*node{
			"effort": enumOf("low"),
			"format": obj(map[string]*node{"type": enumOf("json_schema"), "schema": anyJSON()}),
		}),
		// The one named fallback, nothing else. Checked again against the model.
		"fallbacks": capped(arrOf(obj(map[string]*node{"model": enumOf("claude-sonnet-5")})), 1),
	})

	openAIContent = obj(map[string]*node{
		"type": enumOf("input_text", "input_image", "output_text", "refusal"),
		"text": anyStr(), "image_url": anyStr(), "detail": enumOf("high"),
		"annotations": anyJSON(), "logprobs": anyJSON(), "refusal": anyStr(),
	})
	// Input items are either a plain {role, content} message or an output item
	// echoed back by the stateless tool loop.
	openAIItem = oneOf(
		obj(map[string]*node{"role": enumOf("user", "assistant"), "content": oneOf(anyStr(), arrOf(openAIContent))}),
		typed(map[string]*node{
			"message": withType("message", map[string]*node{
				"id": anyStr(), "status": anyStr(), "role": enumOf("assistant"), "content": arrOf(openAIContent),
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
	openAIBody = obj(map[string]*node{
		"model":             anyStr(),
		"instructions":      anyStr(),
		"input":             arrOf(openAIItem),
		"reasoning":         obj(map[string]*node{"effort": enumOf("low")}),
		"max_output_tokens": anyNum(),
		"store":             pinned(false),
		"include":           arrOf(enumOf("reasoning.encrypted_content")),
		"tools": arrOf(obj(map[string]*node{
			"type": enumOf("function"), "name": anyStr(), "description": anyStr(), "parameters": anyJSON(), "strict": anyBool(),
		})),
		"text": obj(map[string]*node{"format": obj(map[string]*node{
			"type": enumOf("json_schema"), "name": anyStr(), "strict": anyBool(), "schema": anyJSON(),
		})}),
	})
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

// validateBody refuses any body outside the exact lists for its provider.
func validateBody(provider, query string, body []byte) error {
	var doc any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("%w: body is not JSON", ErrNotRecognised)
	}
	root, ok := doc.(map[string]any)
	if !ok {
		return fmt.Errorf("%w: body is not an object", ErrNotRecognised)
	}
	var spec *node
	switch provider {
	case "anthropic":
		spec = anthropicBody
	case "openai":
		spec = openAIBody
	default:
		return fmt.Errorf("%w: unknown provider", ErrNotRecognised)
	}
	if err := spec.check(root, "body"); err != nil {
		return fmt.Errorf("%w: %v", ErrNotRecognised, err)
	}
	if provider == "anthropic" {
		if mt, _ := root["max_tokens"].(float64); mt < 1 || mt > maxAllowedTokens {
			return fmt.Errorf("%w: max_tokens is out of range", ErrNotRecognised)
		}
		// The fallback is named for claude-sonnet-5-5 chat only, on the beta route.
		if _, has := root["fallbacks"]; has && (root["model"] != sonnet55 || query != "beta=true") {
			return fmt.Errorf("%w: a fallback is not allowed here", ErrNotRecognised)
		}
	} else {
		if mt, _ := root["max_output_tokens"].(float64); mt < 1 || mt > maxAllowedTokens {
			return fmt.Errorf("%w: max_output_tokens is out of range", ErrNotRecognised)
		}
		// pinned(false) only rejects store:true; the key must also be present,
		// or OpenAI would keep the default and store the response.
		if v, has := root["store"]; !has || v != false {
			return fmt.Errorf("%w: store must be false", ErrNotRecognised)
		}
	}
	return nil
}

// maxAllowedTokens is the highest max_tokens any GYST call asks for.
const maxAllowedTokens = 4000
