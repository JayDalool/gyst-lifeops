package secretary

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"unicode/utf8"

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

// WithheldError is ErrWithheld plus where it hit: the tool or the request part
// (rules, day brief) and the guard's kind. GYST-313: the plain sentence gave the
// owner no way to know which row to fix. It names a kind and a source, never a
// row's text, so it is as safe to show and log as the sentence itself.
type WithheldError struct{ Source, Kind string }

func (e *WithheldError) Error() string {
	return ErrWithheld.Error() + " (Withheld by " + e.Source + ": " + e.Kind + ".)"
}

func (e *WithheldError) Is(target error) bool { return target == ErrWithheld }

// withheldBy names the kind of the first row of doc that hits. A doc that hits
// without a row (too big, not UTF-8, bad JSON) is unreadable.
func withheldBy(source string, doc []byte) *WithheldError {
	kind := ""
	walkRows(doc, func(row string) bool {
		if !hitText(row) {
			return false
		}
		if ks := guardKinds(row, true); len(ks) > 0 {
			kind = ks[0]
		}
		return true
	})
	if kind == "" {
		kind = kindUnreadable
	}
	return &WithheldError{Source: source, Kind: kind}
}

// ErrOwnWords is the answer to a question that holds a key, code or card number
// typed by Jay himself. Fixed server text, never generated.
var ErrOwnWords = errors.New("That looked like a key, code or card number, so it wasn't sent or saved. Ask again without it.")

// ErrToolFailed is what the model reads when a tool failed in a way the guard
// does not know to be safe, and the cause the turn is cancelled with. The inner
// error can carry a row, a path or a query, and both provider loops copy
// err.Error() into the next request (GYST-255 review). Fixed server text.
var ErrToolFailed = errors.New("That tool could not be read just now, so I stopped. Try again in GYST.")

// safeToolErrors are the fixed sentences the tools may answer with (their
// definitions say the input is never repeated). Any other error is unexpected.
var safeToolErrors = []error{
	errInvalidInput, errInvalidScope, errInvalidState, errUnavailable, errDataUnavailable,
	errBadDate, errDateWindow, ErrWithheld, ErrToolFailed, ErrProposalRefused, ErrInvalidProposal,
}

// safeError returns the fixed sentence err is, or nil. It returns the sentence
// itself, never err, so a wrapper's own text is not passed on.
func safeError(err error) error {
	for _, s := range safeToolErrors {
		if errors.Is(err, s) {
			return s
		}
	}
	return nil
}

// outsideReaders are the tools that read text other people wrote (S11). A call
// taints the turn even when the result holds no event. S11 also covers text that
// came back from a stored card: list_tasks and list_projects taint the turn when a
// returned row was created from a tainted card (GYST-356), so they are not listed here.
var outsideReaders = map[string]bool{"get_day_brief": true, "list_mail": true}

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

// invalidMark stands in for a string that held invalid UTF-8. encoding/json
// repairs such a string to U+FFFD when it marshals or decodes, so the guard
// would never see the bytes (GYST-255 review). markInvalid swaps the string for
// this mark before the value is marshalled; hitText treats the mark as a hit.
// Plain ASCII, so Clean leaves it alone; a real text that holds it fails closed.
const invalidMark = "GUARD_INVALID_UTF8_7F3A9C41"

// hitText is Guard plus the invalid-UTF-8 mark. Every row check uses it.
func hitText(s string) bool {
	return strings.Contains(s, invalidMark) || Guard(s)
}

// decodeStrict decodes one JSON document and refuses what encoding/json would
// quietly accept: a repeated key (the last would win and hide the first),
// anything after the document, and malformed JSON.
func decodeStrict(doc []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	v, err := strictValue(dec)
	if err != nil {
		return nil, false
	}
	if len(bytes.TrimSpace(doc[dec.InputOffset():])) > 0 {
		return nil, false
	}
	return v, true
}

func strictValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch d {
	case '{':
		m := map[string]any{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			k, _ := kt.(string)
			if _, dup := m[k]; dup {
				return nil, errors.New("duplicate key")
			}
			if m[k], err = strictValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token()
		return m, err
	case '[':
		a := []any{}
		for dec.More() {
			e, err := strictValue(dec)
			if err != nil {
				return nil, err
			}
			a = append(a, e)
		}
		_, err := dec.Token()
		return a, err
	}
	return nil, errors.New("unexpected delimiter")
}

func decodeDoc(doc []byte) (any, bool) { return decodeStrict(doc) }

// walkRows calls hit with the text of every row in a JSON document and reports
// whether any call returned true. A document over 1 MB or with invalid UTF-8
// counts as a hit, checked on the bytes before decoding can repair them. A
// document that starts like JSON but is malformed, repeats a key or has data
// after it is a hit too. Anything else is plain text and one row.
func walkRows(doc []byte, hit func(row string) bool) bool {
	if len(doc) > maxGuardBytes || !utf8.Valid(doc) {
		return true
	}
	v, ok := decodeDoc(doc)
	if !ok {
		if t := bytes.TrimSpace(doc); len(t) > 0 && (t[0] == '{' || t[0] == '[') {
			return true
		}
		return hit(string(doc))
	}
	return walkValue(v, hit)
}

// rowHit checks one object's row: every key, every original string on its own
// (the encoder escapes newlines and tabs and puts quotes around the first and
// last line, which changes what a multi-line or multi-word rule sees), and the
// encoded row of its own scalars.
func rowHit(m map[string]any, hit func(string) bool) bool {
	for k := range m {
		if hit(k) {
			return true
		}
	}
	own, _ := ownScalars(m)
	for _, v := range own {
		if s, ok := v.(string); ok && hit(s) {
			return true
		}
	}
	return len(own) > 0 && hit(rowText(own))
}

func walkValue(v any, hit func(string) bool) bool {
	switch x := v.(type) {
	case map[string]any:
		if rowHit(x, hit) {
			return true
		}
		_, kids := ownScalars(x)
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
			} else if scalarHit(e, hit) {
				return true
			}
		}
	default:
		return scalarHit(v, hit)
	}
	return false
}

func scalarHit(v any, hit func(string) bool) bool {
	if s, ok := v.(string); ok && hit(s) {
		return true
	}
	return hit(encodeJSON(v))
}

// resultWithheld reports whether any row of an encoded tool result hits.
func resultWithheld(out string) bool {
	return walkRows([]byte(out), hitText)
}

// sensitiveRow reports whether an item must be hidden: the row as the model
// would read it hits, or any raw free-text field does. The raw text is checked
// because Clean caps a field and can cut a key in two, which would hide it
// from the row check.
func sensitiveRow(row map[string]any, raws ...string) bool {
	for _, r := range raws {
		if hitText(r) {
			return true
		}
	}
	return rowHit(row, hitText)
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
				if rowHit(ee, hitText) {
					n++
					continue
				}
				ne, cn := pruneRows(ee)
				out, n = append(out, ne), n+cn
			case []any:
				ne, cn := pruneRows(ee)
				out, n = append(out, ne), n+cn
			default:
				if scalarHit(e, hitText) {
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
	marked, invalid := markInvalid(v)
	raw, err := json.Marshal(marked)
	if err != nil {
		return v
	}
	if !invalid && !walkRows(raw, hitText) {
		return v
	}
	doc, ok := decodeDoc(raw)
	if !ok {
		return marked
	}
	// With invalid text the marked copy is what is left when nothing could be
	// pruned, so the tool gate still sees the mark and stops the turn.
	return c.hideSensitiveDoc(doc, marked)
}

var marshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()

// markInvalid returns a copy of v in which every string with invalid UTF-8 (in
// a value or a map key) is replaced by invalidMark, and whether there was one.
// v itself is not changed. A type with its own MarshalJSON is left as it is.
func markInvalid(v any) (any, bool) {
	if v == nil {
		return nil, false
	}
	out, found := markValue(reflect.ValueOf(v))
	if !found {
		return v, false
	}
	return out.Interface(), true
}

func markValue(v reflect.Value) (reflect.Value, bool) {
	t := v.Type()
	if t.Implements(marshalerType) || reflect.PointerTo(t).Implements(marshalerType) {
		return v, false
	}
	switch v.Kind() {
	case reflect.String:
		if !utf8.ValidString(v.String()) {
			return reflect.ValueOf(invalidMark).Convert(t), true
		}
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		inner, found := markValue(v.Elem())
		if !found {
			return v, false
		}
		if v.Kind() == reflect.Interface {
			return inner, true
		}
		p := reflect.New(t.Elem())
		p.Elem().Set(inner)
		return p, true
	case reflect.Slice:
		if v.IsNil() || t.Elem().Kind() == reflect.Uint8 {
			return v, false
		}
		var out reflect.Value
		for i := 0; i < v.Len(); i++ {
			if e, found := markValue(v.Index(i)); found {
				if !out.IsValid() {
					out = reflect.MakeSlice(t, v.Len(), v.Len())
					reflect.Copy(out, v)
				}
				out.Index(i).Set(e)
			}
		}
		if out.IsValid() {
			return out, true
		}
	case reflect.Array:
		var out reflect.Value
		for i := 0; i < v.Len(); i++ {
			if e, found := markValue(v.Index(i)); found {
				if !out.IsValid() {
					out = reflect.New(t).Elem()
					out.Set(v)
				}
				out.Index(i).Set(e)
			}
		}
		if out.IsValid() {
			return out, true
		}
	case reflect.Map:
		if v.IsNil() {
			return v, false
		}
		var out reflect.Value
		iter := v.MapRange()
		for iter.Next() {
			k, kf := markValue(iter.Key())
			e, ef := markValue(iter.Value())
			if !kf && !ef {
				continue
			}
			if !out.IsValid() {
				out = reflect.MakeMapWithSize(t, v.Len())
				for it := v.MapRange(); it.Next(); {
					out.SetMapIndex(it.Key(), it.Value())
				}
			}
			out.SetMapIndex(iter.Key(), reflect.Value{})
			out.SetMapIndex(k, e)
		}
		if out.IsValid() {
			return out, true
		}
	case reflect.Struct:
		var out reflect.Value
		for i := 0; i < v.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			if e, found := markValue(v.Field(i)); found {
				if !out.IsValid() {
					out = reflect.New(t).Elem()
					out.Set(v)
				}
				out.Field(i).Set(e)
			}
		}
		if out.IsValid() {
			return out, true
		}
	}
	return v, false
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
	t.Run = func(ctx context.Context, input json.RawMessage) (out string, err error) {
		if cause := context.Cause(ctx); errors.Is(cause, ErrWithheld) || errors.Is(cause, ErrToolFailed) {
			return "", cause
		}
		stop := func(cause error) (string, error) {
			if cancel := gateOf(ctx); cancel != nil {
				cancel(cause)
			}
			return "", cause
		}
		// A panic in a tool must not unwind the turn, and its value must not be
		// printed anywhere.
		defer func() {
			if recover() != nil {
				out, err = stop(ErrToolFailed)
			}
		}()
		res, ierr := inner(ctx, input)
		if ierr != nil {
			if safe := safeError(ierr); safe != nil {
				return "", safe
			}
			return stop(ErrToolFailed)
		}
		if resultWithheld(res) {
			c.noteSkips(1)
			return stop(withheldBy("tool "+t.Name, []byte(res)))
		}
		// S11: a tool that reads other people's text, or any result that carries an
		// untrusted Envelope, taints the rest of the turn.
		if outsideReaders[t.Name] || strings.Contains(res, `"untrusted":true`) {
			c.MarkTainted()
		}
		return res, nil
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
		return nil, withheldBy("rules", []byte(rules))
	}
	if len(brief) > 0 && walkRows(brief, hitText) {
		return nil, withheldBy("day brief", brief)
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

func (c *Catalogue) noteSkips(n int) {
	c.skippedMu.Lock()
	c.skipped += n
	c.skippedMu.Unlock()
	noteSkip(c.deps.Service.Clock.TodayString(), n)
}
