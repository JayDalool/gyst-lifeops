package secretary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"

	"lifeops-tracker/internal/healthcoach"
)

// What the guard does with a hit (Issue #242). guard.go finds; this file
// withholds. The unit rule: the guard never checks two pieces of data as one
// text. The units are the owner's typed question, each History message, each
// row of each tool result, each row of the day brief, and the rules text. A
// row is one JSON object's own scalar fields; each scalar in an array is a row
// of its own; walkRows goes down into every object and array.

// ErrWithheld is what a tool answers for an item that holds a key or licence
// number, and the cause a turn is cancelled with. Fixed server text, never
// generated.
var ErrWithheld = errors.New("That item contains a key or licence number, so I didn't read it. Open it in GYST.")

// ErrOwnWords is the answer to a question that holds a key, code or card number
// typed by Jay himself. Fixed server text, never generated.
var ErrOwnWords = errors.New("That looked like a key, code or card number, so it wasn't sent or saved. Ask again without it.")

type gateKey struct{}

// WithGate returns a context a tool hit can cancel. The turn passes it to the
// provider, whose tool loop reuses it for the next request, so a cancelled
// context sends no further request. Read the reason with context.Cause: it is
// ErrWithheld when the guard stopped the turn.
func WithGate(parent context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	return context.WithValue(ctx, gateKey{}, cancel), cancel
}

func gateOf(ctx context.Context) context.CancelCauseFunc {
	cancel, _ := ctx.Value(gateKey{}).(context.CancelCauseFunc)
	return cancel
}

// ---- rows -----------------------------------------------------------------------

// encodeJSON is the row encoding: compact, keys sorted, no HTML escaping, so a
// "<" in a Message-ID is one byte as it is in the text Jay would read.
func encodeJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}

func isContainer(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}

// rowText is the text of an object's own scalar fields, as the guard reads it.
func rowText(m map[string]any) string { return encodeJSON(m) }

// ownScalars splits an object into the scalars that make its row and the
// objects and arrays below it.
func ownScalars(m map[string]any) (own map[string]any, kids []any) {
	own = map[string]any{}
	for k, v := range m {
		if isContainer(v) {
			kids = append(kids, v)
		} else {
			own[k] = v
		}
	}
	return own, kids
}

func decodeDoc(doc []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	return v, true
}

// walkRows calls hit with the text of every row in a JSON document and reports
// whether any call returned true. A document over 1 MB counts as a hit; one
// that is not JSON is one row.
func walkRows(doc []byte, hit func(row string) bool) bool {
	if len(doc) > maxGuardBytes {
		return true
	}
	v, ok := decodeDoc(doc)
	if !ok {
		return hit(string(doc))
	}
	return walkValue(v, hit)
}

func walkValue(v any, hit func(string) bool) bool {
	switch x := v.(type) {
	case map[string]any:
		own, kids := ownScalars(x)
		if len(own) > 0 && hit(rowText(own)) {
			return true
		}
		for _, k := range kids {
			if walkValue(k, hit) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if isContainer(e) {
				if walkValue(e, hit) {
					return true
				}
			} else if hit(encodeJSON(e)) {
				return true
			}
		}
	default:
		return hit(encodeJSON(v))
	}
	return false
}

// resultWithheld reports whether any row of an encoded tool result hits.
func resultWithheld(out string) bool {
	return walkRows([]byte(out), Guard)
}

// sensitiveRow reports whether an item must be hidden: the row as the model
// would read it hits, or any raw free-text field does. The raw text is checked
// because Clean caps a field and can cut a key in two, which would hide it
// from the row check.
func sensitiveRow(row map[string]any, raws ...string) bool {
	for _, r := range raws {
		if Guard(r) {
			return true
		}
	}
	return Guard(rowText(row))
}

// pruneRows removes every array element whose own row hits, with all that is
// below it, and counts them. A hit in an object that is not in an array has no
// row to leave out: it is left for the tool gate, which stops the turn.
func pruneRows(v any) (any, int) {
	switch x := v.(type) {
	case map[string]any:
		n := 0
		for k, c := range x {
			if isContainer(c) {
				nc, cn := pruneRows(c)
				x[k] = nc
				n += cn
			}
		}
		return x, n
	case []any:
		out := make([]any, 0, len(x))
		n := 0
		for _, e := range x {
			switch ee := e.(type) {
			case map[string]any:
				if own, _ := ownScalars(ee); len(own) > 0 && Guard(rowText(own)) {
					n++
					continue
				}
				ne, cn := pruneRows(ee)
				out, n = append(out, ne), n+cn
			case []any:
				ne, cn := pruneRows(ee)
				out, n = append(out, ne), n+cn
			default:
				if Guard(encodeJSON(e)) {
					n++
					continue
				}
				out = append(out, e)
			}
		}
		return out, n
	}
	return v, 0
}

// hideSensitive is the Health tools' row filter. A result with no hit comes
// back as it is (the same value, so the Coach's bytes and the Secretary's agree);
// otherwise each hitting list item is left out and hidden_sensitive says how
// many.
func (c *Catalogue) hideSensitive(v any) any {
	raw, err := json.Marshal(v)
	if err != nil || !walkRows(raw, Guard) {
		return v
	}
	doc, ok := decodeDoc(raw)
	if !ok {
		return v
	}
	return c.hideSensitiveDoc(doc, v)
}

// hideSensitiveDoc prunes an already generic value; orig is returned when
// nothing could be left out.
func (c *Catalogue) hideSensitiveDoc(doc, orig any) any {
	pruned, n := pruneRows(doc)
	m, ok := pruned.(map[string]any)
	if n == 0 || !ok {
		return orig
	}
	m["hidden_sensitive"] = n
	c.noteSkips(n)
	return m
}

// ---- the tool gate ----------------------------------------------------------------

// gate wraps one tool of the Secretary's Catalogue. If the turn was already
// stopped, it answers without reading anything. Otherwise it reads the result
// by rows: a hit drops the whole result and, when the context came from
// WithGate, cancels it with ErrWithheld, so the provider's loop sends no
// further request. Without WithGate the result is still dropped (fail closed).
func (c *Catalogue) gate(t healthcoach.Tool) healthcoach.Tool {
	inner := t.Run
	t.Run = func(ctx context.Context, input json.RawMessage) (string, error) {
		if errors.Is(context.Cause(ctx), ErrWithheld) {
			return "", ErrWithheld
		}
		out, err := inner(ctx, input)
		if err != nil {
			return "", err
		}
		if resultWithheld(out) {
			c.noteSkips(1)
			if cancel := gateOf(ctx); cancel != nil {
				cancel(ErrWithheld)
			}
			return "", ErrWithheld
		}
		return out, nil
	}
	return t
}

// ---- the question and the request ------------------------------------------------------

// CheckText checks the question Jay typed, alone. A hit is ErrOwnWords. The turn
// code (GYST-256) keeps this order: CheckText first, then CheckRequest, both
// before the chat row is stored, before any log of the text and before the
// spend reservation (GYST-199). A refused question is never stored and nothing
// is written or logged for it.
func CheckText(question string) error {
	if Guard(question) {
		return ErrOwnWords
	}
	return nil
}

// CheckRequest is the last look before a request goes out, one unit at a time:
// the rules text whole, the day brief row by row, and each History message
// alone (never the System text as one string: the brief's dates sit next to its
// titles). The last History message is the question: a hit is ErrOwnWords. An
// earlier message that hits is left out whole and counted, so one past reply
// that names a "2FA" task next to a date does not lock the conversation. A hit
// in the rules text or the brief is ErrWithheld. The turn builds System from the
// rules and brief it passed here.
func CheckRequest(rules string, brief []byte, history []healthcoach.Message) (kept []healthcoach.Message, err error) {
	if Guard(rules) {
		return nil, ErrWithheld
	}
	if len(brief) > 0 && walkRows(brief, Guard) {
		return nil, ErrWithheld
	}
	kept = make([]healthcoach.Message, 0, len(history))
	for i, m := range history {
		if !Guard(m.Text) {
			kept = append(kept, m)
			continue
		}
		if i == len(history)-1 {
			return nil, ErrOwnWords
		}
		noteSkip("", 1)
	}
	return kept, nil
}

// ---- counts only ---------------------------------------------------------------------

// A skip is logged as a count: secretary.guard.skip with count=1 for each
// withheld row or left-out message, and secretary.guard.daily with the app
// day's total, once, when the day turns. Never an id, a kind, the text or a hash.
var skips struct {
	mu  sync.Mutex
	day string
	n   int
}

// noteSkip counts n withheld items. day is the app day from Service.Clock; ""
// (CheckRequest has no clock) counts on the day last seen.
func noteSkip(day string, n int) {
	skips.mu.Lock()
	defer skips.mu.Unlock()
	rollDayLocked(day)
	for i := 0; i < n; i++ {
		slog.Info("secretary guard", "event", "secretary.guard.skip", "count", 1)
	}
	skips.n += n
}

// rollGuardDay starts a Catalogue's day, so the day before gets its total even
// when nothing is withheld on the new day.
func rollGuardDay(day string) {
	skips.mu.Lock()
	defer skips.mu.Unlock()
	rollDayLocked(day)
}

func rollDayLocked(day string) {
	if day == "" || day == skips.day {
		return
	}
	if skips.n > 0 {
		slog.Info("secretary guard", "event", "secretary.guard.daily", "count", skips.n)
	}
	skips.day, skips.n = day, 0
}

func (c *Catalogue) noteSkips(n int) { noteSkip(c.deps.Service.Clock.TodayString(), n) }
