// Package guard also holds the S16 sensitive-value filter (GYST-204 P3). It is
// pure: no network, no database, no clock, nothing imported from the rest of
// the app, and nothing calls it yet. P4 wires it before the prompt and inside
// GYST-199's single AI transport.
package guard

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// MaxBody is the largest request body that is read. Anything larger, or any
// body that does not decode as JSON, counts as a hit: a filter that cannot read
// a request must not let it through.
const MaxBody = 1 << 20

// Result says whether the text held something S16 names. The kinds are kept
// for tests only: S16 forbids logging the value, its kind or its position, so
// the exported surface is one boolean.
type Result struct {
	kinds []Kind
}

// Hit reports whether any detector fired.
func (r Result) Hit() bool { return len(r.kinds) > 0 }

// Screen reads one piece of text (a question, a history turn, a tool result,
// a profile or system text).
func Screen(text string) Result {
	if text == "" {
		return Result{}
	}
	return Result{kinds: detect(normalize(text))}
}

// skipPaths are the exact JSON paths ("[]" is any array element) whose values
// are identifiers, signatures or binary payloads the model needs byte-exact and
// that cannot hold typed text: the model id, roles, block types, message and
// tool ids, signatures, redacted thinking and encrypted content, image data.
// GYST-204 P3 review: skipping the bare key names at any depth let a card
// through under a tool_use input "data" or a tool result, so only the paths a
// request really uses for these are skipped and every other key is read. A
// photo cannot be read by a text filter at all and is a stated limit (S16).
var skipPaths = buildSkipPaths()

func buildSkipPaths() map[string]bool {
	m := map[string]bool{"model": true, "messages.[].role": true}
	// A content block sits in a message, in a system array, or inside a
	// tool_result's own content array.
	blocks := []string{"messages.[].content.[]", "messages.[].content.[].content.[]", "system.[]"}
	keys := []string{"type", "id", "tool_use_id", "signature", "data", "encrypted_content", "source.type", "source.media_type", "source.data"}
	for _, b := range blocks {
		for _, k := range keys {
			m[b+"."+k] = true
		}
	}
	return m
}

// ScreenBody reads a whole request body. Every JSON string and number outside
// skipPaths is joined, in document order, into one text, so a value split over
// two text blocks, two turns, or a key and its value is read as one. A body
// over MaxBody, or one that is not JSON, is a hit.
func ScreenBody(body []byte) Result {
	if len(body) > MaxBody {
		return Result{kinds: []Kind{"unreadable"}}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return Result{kinds: []Kind{"unreadable"}}
	}
	// Two readings of the same body, read as one text: values alone (so a
	// number split over two text blocks is adjacent) and keys with values (so
	// "account number" and its value read as one sentence).
	var plain, keyed strings.Builder
	collect(&plain, &keyed, v, "")
	return Screen(plain.String() + "\n\n" + keyed.String())
}

func collect(plain, keyed *strings.Builder, v any, path string) {
	switch x := v.(type) {
	case string:
		plain.WriteString(x)
		plain.WriteByte('\n')
		keyed.WriteString(x)
		keyed.WriteByte('\n')
	case json.Number:
		plain.WriteString(x.String())
		plain.WriteByte('\n')
		keyed.WriteString(x.String())
		keyed.WriteByte('\n')
	case []any:
		for _, e := range x {
			collect(plain, keyed, e, join(path, "[]"))
		}
	case map[string]any:
		// Keys are visited in the decoder's map order, which is random; sort so
		// a split across keys is read the same way every time.
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := join(path, k)
			if skipPaths[p] {
				continue
			}
			keyed.WriteString(k)
			keyed.WriteString(": ")
			collect(plain, keyed, x[k], p)
		}
	}
}

func join(path, k string) string {
	if path == "" {
		return k
	}
	return path + "." + k
}
