package healthcoach

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/spendmeter"
)

// recordingProvider stands in for the provider behind the real Meter. It
// answers every send with reply and records the model each request named.
// Nothing leaves the process.
type recordingProvider struct {
	calls  atomic.Int64
	reply  string
	models []string
	// fallbacks is the raw fallbacks value of each request ("" when absent).
	fallbacks []string
	// bodies is the raw body of each request, for bound checks.
	bodies [][]byte
}

func (p *recordingProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	raw, _ := io.ReadAll(req.Body)
	var m struct {
		Model     string          `json:"model"`
		Fallbacks json.RawMessage `json:"fallbacks"`
	}
	_ = json.Unmarshal(raw, &m)
	p.bodies = append(p.bodies, raw)
	p.models = append(p.models, m.Model)
	p.fallbacks = append(p.fallbacks, string(m.Fallbacks))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(p.reply)),
		Request:    req,
	}, nil
}

// wiredMeter is the production shape: a Meter on a migrated ledger, with the
// provider behind it replaced by the fake.
func wiredMeter(t *testing.T, fake *recordingProvider) (*spendmeter.Meter, *sql.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "gyst.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := db.Migrate(database, filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	c := clock.Clock{Now: func() time.Time { return now }, Loc: clock.System().Loc}
	return &spendmeter.Meter{Ledger: spendmeter.NewLedger(database, c), Next: fake}, database
}

func coachRequest() Request {
	return Request{System: "test system", History: []Message{{Role: "user", Text: "hello"}}}
}

// An allowed Coach chat and an allowed meal photo both go through the real
// wiring: the call is labelled, reserved, sent once and settled to one row.
func TestCoachAndPhotoSendThroughMeterAndSettle(t *testing.T) {
	photoJSON, _ := json.Marshal(goodVision)
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, database := wiredMeter(t, fake)
	a := NewAnthropic("test-only-key", "", m)

	res, err := a.Respond(context.Background(), coachRequest())
	if err != nil || res.Text != "ok" {
		t.Fatalf("coach: text %q err %v", res.Text, err)
	}

	fake.reply = message("end_turn", `[{"type":"text","text":`+string(photoJSON)+`}]`)
	if _, err := a.AnalyzeFoodPhoto(context.Background(), fakeJPEG); err != nil {
		t.Fatalf("photo: %v", err)
	}

	if got := fake.calls.Load(); got != 2 {
		t.Fatalf("sends reaching the provider = %d, want 2", got)
	}
	rows, err := database.Query(`SELECT agent, task, state FROM ai_spend_ledger ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var agent, task, state string
		if err := rows.Scan(&agent, &task, &state); err != nil {
			t.Fatal(err)
		}
		got = append(got, agent+"/"+task+"/"+state)
	}
	want := []string{"coach/chat/settled", "camera/meal_photo/settled"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("ledger rows %v, want %v", got, want)
	}
}

// A blank chat or photo model means claude-sonnet-5-5 (c6). Chat names the
// claude-sonnet-5 fallback; the photo carries none.
func TestDefaultModelIsSonnet55ForChatAndPhotos(t *testing.T) {
	if DefaultAnthropicModel != "claude-sonnet-5-5" {
		t.Fatalf("default model %q, want claude-sonnet-5-5", DefaultAnthropicModel)
	}
	photoJSON, _ := json.Marshal(goodVision)
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, _ := wiredMeter(t, fake)
	a := NewAnthropic("test-only-key", "", m)
	if _, err := a.Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	fake.reply = message("end_turn", `[{"type":"text","text":`+string(photoJSON)+`}]`)
	if _, err := a.AnalyzeFoodPhoto(context.Background(), fakeJPEG); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(fake.models) != "[claude-sonnet-5-5 claude-sonnet-5-5]" {
		t.Fatalf("models sent %v, want claude-sonnet-5-5 for chat and photo", fake.models)
	}
	if fake.fallbacks[0] != `[{"model":"claude-sonnet-5"}]` || fake.fallbacks[1] != "" {
		t.Fatalf("fallbacks sent %q, want only the named chat fallback", fake.fallbacks)
	}
}

// A model Jay saved is used as saved; the Sonnet default never replaces it.
func TestSavedOpusModelIsNotOverwritten(t *testing.T) {
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, _ := wiredMeter(t, fake)
	if _, err := NewAnthropic("test-only-key", "claude-opus-5-5", m).Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	if len(fake.models) != 1 || fake.models[0] != "claude-opus-5-5" {
		t.Fatalf("models sent %v, want the saved claude-opus-5-5", fake.models)
	}
	if fake.fallbacks[0] != "" {
		t.Fatalf("Opus must carry no fallback, got %s", fake.fallbacks[0])
	}
}

// At the hard cap, nothing is sent and the caller gets the Settings sentence.
func TestHardCapRefusesBeforeAnySendWithSentence(t *testing.T) {
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, database := wiredMeter(t, fake)
	at := clock.FormatInstant(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
	if _, err := database.Exec(`INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('seed', 'seed', 'anthropic', 'claude-sonnet-5', 'normal', 'reserved', ?, '2026-12-13', 1, ?, '2026-12')`,
		spendmeter.HardCapMicro, at); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE ai_spend_ledger SET state = 'settled', settled_micro = ?, settled_at = ?, input_tokens = 1, output_tokens = 1, served_model = 'claude-sonnet-5'`, spendmeter.HardCapMicro, at); err != nil {
		t.Fatal(err)
	}
	_, err := NewAnthropic("test-only-key", "", m).Respond(context.Background(), coachRequest())
	if !errors.Is(err, ErrSpendHardCap) {
		t.Fatalf("want ErrSpendHardCap, got %v", err)
	}
	if fake.calls.Load() != 0 {
		t.Fatalf("a refused call reached the provider %d times", fake.calls.Load())
	}
}

// A model with no verified price is refused with its own sentence.
func TestUnpricedModelRefusedWithSentence(t *testing.T) {
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, _ := wiredMeter(t, fake)
	_, err := NewAnthropic("test-only-key", "claude-unpriced-test", m).Respond(context.Background(), coachRequest())
	if !errors.Is(err, ErrSpendNoPrice) {
		t.Fatalf("want ErrSpendNoPrice, got %v", err)
	}
	if fake.calls.Load() != 0 {
		t.Fatalf("an unpriced call reached the provider")
	}
}

// With no meter, OpenAI and Anthropic both refuse with the generic sentence.
func TestUnwiredRefusesBothProvidersWithSentence(t *testing.T) {
	ctx := context.Background()
	if _, err := NewOpenAI("test-only-key", "", nil).Respond(ctx, coachRequest()); !errors.Is(err, ErrSpendRefused) {
		t.Fatalf("openai: want ErrSpendRefused, got %v", err)
	}
	if _, err := NewAnthropic("test-only-key", "", nil).Respond(ctx, coachRequest()); !errors.Is(err, ErrSpendRefused) {
		t.Fatalf("anthropic: want ErrSpendRefused, got %v", err)
	}
}

// Every spend-guard refusal maps to one user sentence, even when wrapped.
func TestSpendRefusalsMapToUserSentences(t *testing.T) {
	cases := map[error]error{
		spendmeter.ErrPaused:         ErrSpendPaused,
		spendmeter.ErrOperatingLimit: ErrSpendOperatingLimit,
		spendmeter.ErrHardCap:        ErrSpendHardCap,
		spendmeter.ErrNoPrice:        ErrSpendNoPrice,
		spendmeter.ErrTooLarge:       ErrSpendTooLarge,
		spendmeter.ErrNotWired:       ErrSpendRefused,
		spendmeter.ErrNoLabel:        ErrSpendRefused,

		spendmeter.ErrLedgerUnreadable: ErrSpendLedgerUnreadable,
	}
	for in, want := range cases {
		if got := spendRefusal(fmt.Errorf("send: %w", in)); !errors.Is(got, want) {
			t.Errorf("%v -> %v, want %v", in, got, want)
		}
	}
	if spendRefusal(ErrUnavailable) != nil {
		t.Fatal("a provider failure must not map to a spend sentence")
	}
}

// statusProvider answers every send with one status and the retry-inviting
// headers the SDK obeys, and counts what reached it.
type statusProvider struct {
	calls  atomic.Int64
	status int
	body   string
}

func (p *statusProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	io.Copy(io.Discard, req.Body)
	return &http.Response{
		StatusCode: p.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "X-Should-Retry": []string{"true"}, "Retry-After-Ms": []string{"1"}},
		Body:       io.NopCloser(strings.NewReader(p.body)),
		Request:    req,
	}, nil
}

// One question is exactly one send and one ledger row, and a 429 the SDK would
// have retried is not retried (GYST-199 c1: one send per reservation).
func TestOneQuestionIsOneSendAndOneRowAndA429IsNotRetried(t *testing.T) {
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, database := wiredMeter(t, fake)
	if _, err := NewAnthropic("test-only-key", "", m).Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if fake.calls.Load() != 1 || count() != 1 {
		t.Fatalf("sends %d, rows %d, want 1 and 1", fake.calls.Load(), count())
	}

	busy := &statusProvider{status: 429, body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`}
	m2, db2 := wiredMeter(t, nil)
	m2.Next = busy
	_, err := NewAnthropic("test-only-key", "", m2).Respond(context.Background(), coachRequest())
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("429: want ErrBusy, got %v", err)
	}
	var rows int
	if err := db2.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if busy.calls.Load() != 1 || rows != 1 {
		t.Fatalf("429: sends %d, rows %d, want 1 and 1", busy.calls.Load(), rows)
	}

	// OpenAI has no retry loop either: one question, one send.
	o := &statusProvider{status: 429, body: `{}`}
	m3, _ := wiredMeter(t, nil)
	m3.Next = o
	NewOpenAI("test-only-key", "", m3).Respond(context.Background(), coachRequest())
	if o.calls.Load() > 1 {
		t.Fatalf("openai sent %d times for one question", o.calls.Load())
	}
}

// seqProvider answers each send with the next reply, so a tool loop runs.
type seqProvider struct {
	replies []string
	calls   atomic.Int64
}

func (p *seqProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	i := int(p.calls.Add(1)) - 1
	io.Copy(io.Discard, req.Body)
	return &http.Response{
		StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(p.replies[i])), Request: req,
	}, nil
}

// The real request builders, replayed tool turns included, pass the meter's
// exact allowlist on both providers (nothing the adapters send is refused).
func TestRealBuildersPassTheAllowlistWithToolLoops(t *testing.T) {
	tools := []Tool{{Name: "get_today", Description: "today", Run: func(context.Context, json.RawMessage) (string, error) { return `{"left":1}`, nil }}}
	req := Request{System: "rules", History: []Message{{Role: "user", Text: "q"}, {Role: "assistant", Text: "a"}, {Role: "user", Text: "q2"}}, Tools: tools}

	anth := &seqProvider{replies: []string{
		message("tool_use", `[{"type":"text","text":"Checking."},{"type":"tool_use","id":"tu_1","name":"get_today","input":{"day":"today"}}]`),
		message("end_turn", `[{"type":"text","text":"done"}]`),
	}}
	m, database := wiredMeter(t, nil)
	m.Next = anth
	if res, err := NewAnthropic("test-only-key", "", m).Respond(context.Background(), req); err != nil || res.Text != "done" {
		t.Fatalf("anthropic tool loop: %q %v", res.Text, err)
	}

	oai := &seqProvider{replies: []string{
		`{"status":"completed","usage":{"input_tokens":3,"output_tokens":2},"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"x","summary":[]},{"type":"function_call","id":"fc_1","call_id":"c1","name":"get_today","arguments":"{}","status":"completed"}]}`,
		`{"status":"completed","usage":{"input_tokens":3,"output_tokens":2},"output":[{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}]}`,
	}}
	m.Next = oai
	if res, err := NewOpenAI("test-only-key", "gpt-6.1-sol", m).Respond(context.Background(), req); err != nil || res.Text != "done" {
		t.Fatalf("openai tool loop: %q %v", res.Text, err)
	}
	// OpenAI photos have no verified image price: refused, nothing sent, no row.
	sent := oai.calls.Load()
	m.Next = oai
	if _, err := NewOpenAI("test-only-key", "", m).AnalyzeFoodPhoto(context.Background(), fakeJPEG); !errors.Is(err, ErrSpendNoPrice) {
		t.Fatalf("openai photo: want ErrSpendNoPrice, got %v", err)
	}
	if oai.calls.Load() != sent {
		t.Fatal("an OpenAI photo reached the provider")
	}
	var rows int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger`).Scan(&rows)
	if rows != 4 {
		t.Fatalf("ledger rows %d, want 4 (two sends per loop)", rows)
	}
}

// The plan's sentences, word for word, and the ledger-unreadable case: a
// closed database is refused with its own sentence, never the generic failure.
func TestFixedSpendSentencesAndUnreadableLedger(t *testing.T) {
	if got := ErrSpendOperatingLimit.Error(); got != "The AI budget for this month is used up for questions and photos. It opens again on the 1st." {
		t.Fatalf("over-20 sentence: %q", got)
	}
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, database := wiredMeter(t, fake)
	database.Close()
	_, err := NewAnthropic("test-only-key", "", m).Respond(context.Background(), coachRequest())
	if !errors.Is(err, ErrSpendLedgerUnreadable) || fake.calls.Load() != 0 {
		t.Fatalf("closed ledger: err %v, sends %d", err, fake.calls.Load())
	}
	for _, e := range SpendRefusals {
		if e.Error() == ErrUnavailable.Error() || e.Error() == ErrCreditExhausted.Error() {
			t.Fatalf("a spend sentence reads like a provider failure: %v", e)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// GYST-199 review (code p8 #1, security p5 #1): an extra option passed to the
// internal builder, a later WithHTTPClient or WithMaxRetries, must not replace
// the meter or the one-send retry policy. The budget is exhausted, so a
// request that reached either transport would be a send that skipped the meter.
func TestExtraOptionsCannotReplaceTheMeterOrRetryPolicy(t *testing.T) {
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, database := wiredMeter(t, fake)
	at := clock.FormatInstant(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
	if _, err := database.Exec(`INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('seed', 'seed', 'anthropic', 'claude-sonnet-5', 'normal', 'reserved', ?, '2026-12-13', 1, ?, '2026-12')`,
		spendmeter.HardCapMicro, at); err != nil {
		t.Fatal(err)
	}
	var stray atomic.Int64
	strayClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		stray.Add(1)
		return nil, errors.New("stray transport reached")
	})}
	a := newAnthropic("test-only-key", "", m, option.WithHTTPClient(strayClient), option.WithMaxRetries(5))
	if _, err := a.Respond(context.Background(), coachRequest()); err == nil {
		t.Fatal("a request at the hard cap succeeded")
	}
	if stray.Load() != 0 || fake.calls.Load() != 0 {
		t.Fatalf("sends: stray client %d, provider %d, want 0 and 0", stray.Load(), fake.calls.Load())
	}
}

// GYST-199 review (code p8 #3): the reservation for the real photo and chat
// builders is at least an independent bill: one token per body byte outside
// image data, schemas twice, each image at the 4784-token maximum, 2048 tokens
// of provider prompt, input priced as a 1-hour cache write (2x Sonnet 5.5's
// 2 USD per MTok), max_tokens of output at 10 USD per MTok, all x1.1, and the
// same again for the named fallback on chat.
func TestRealBuildersReserveAtLeastAnIndependentBill(t *testing.T) {
	photoJSON, _ := json.Marshal(goodVision)
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, _ := wiredMeter(t, fake)
	a := NewAnthropic("test-only-key", "", m)
	if _, err := a.Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	fake.reply = message("end_turn", `[{"type":"text","text":`+string(photoJSON)+`}]`)
	if _, err := a.AnalyzeFoodPhoto(context.Background(), fakeJPEG); err != nil {
		t.Fatal(err)
	}
	for i, body := range fake.bodies {
		var doc map[string]any
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		var imageBytes, images, schemaBytes int64
		raw := func(v any) int64 { b, _ := json.Marshal(v); return int64(len(b)) }
		if tools, ok := doc["tools"]; ok {
			schemaBytes += raw(tools)
		}
		if oc, ok := doc["output_config"].(map[string]any); ok {
			if f, ok := oc["format"].(map[string]any); ok {
				schemaBytes += raw(f["schema"])
			}
		}
		for _, msg := range doc["messages"].([]any) {
			blocks, _ := msg.(map[string]any)["content"].([]any)
			for _, b := range blocks {
				bm, _ := b.(map[string]any)
				if bm["type"] == "image" {
					images++
					imageBytes += int64(len(bm["source"].(map[string]any)["data"].(string)))
				}
			}
		}
		tokens := int64(len(body)) - imageBytes + schemaBytes + images*4784 + 2048
		oneModel := float64(tokens*2)*2.0 + float64(4000)*10.0 // micro-USD: a token at 2 USD per MTok is 2 micro-USD
		bill := int64(oneModel * 1.1)
		if i == 0 { // chat names the claude-sonnet-5 fallback: both attempts
			bill *= 2
		}
		got, err := spendmeter.Bound(body)
		if err != nil {
			t.Fatal(err)
		}
		if got < bill {
			t.Errorf("request %d: bound %d is below the independent bill %d", i, got, bill)
		}
	}
}

// GYST-199 review (code p8 #8): a request that only exceeds the room left is
// not "the budget is used up". At 19.80 a smaller request still fits; at 19.95
// this one does not, and both Coach and the camera say so; at 20.00 the
// month's budget is used up.
func TestRefusalBelowTheLineIsNotUsedUp(t *testing.T) {
	photoJSON, _ := json.Marshal(goodVision)
	for _, c := range []struct {
		name    string
		settled int64
		want    error // nil means the send goes
	}{
		{"room for it", 19_800_000, nil},
		{"over the room left", 19_950_000, ErrSpendRoom},
		{"used up", 20_000_000, ErrSpendOperatingLimit},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
			m, database := wiredMeter(t, fake)
			at := clock.FormatInstant(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
			if _, err := database.Exec(`INSERT INTO ai_spend_ledger
				(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
				VALUES ('seed', 'seed', 'anthropic', 'claude-sonnet-5', 'normal', 'reserved', ?, '2026-12-13', 1, ?, '2026-12')`, c.settled, at); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`UPDATE ai_spend_ledger SET state = 'settled', settled_micro = ?, settled_at = ?, input_tokens = 1, output_tokens = 1, served_model = 'claude-sonnet-5'`, c.settled, at); err != nil {
				t.Fatal(err)
			}
			a := NewAnthropic("test-only-key", "", m)
			_, chatErr := a.Respond(context.Background(), coachRequest())
			fake.reply = message("end_turn", `[{"type":"text","text":`+string(photoJSON)+`}]`)
			_, photoErr := a.AnalyzeFoodPhoto(context.Background(), fakeJPEG)
			for surface, err := range map[string]error{"coach": chatErr, "camera": photoErr} {
				switch {
				case c.want == nil && err != nil:
					t.Errorf("%s: %v, want the send to go", surface, err)
				case c.want != nil && !errors.Is(err, c.want):
					t.Errorf("%s: %v, want %v", surface, err, c.want)
				case c.want == ErrSpendRoom && errors.Is(err, ErrSpendOperatingLimit):
					t.Errorf("%s: a below-the-line refusal reads as used up", surface)
				}
			}
		})
	}
}
