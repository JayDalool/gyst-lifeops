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
}

func (p *recordingProvider) RoundTrip(req *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	raw, _ := io.ReadAll(req.Body)
	var m struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(raw, &m)
	p.models = append(p.models, m.Model)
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

// Sonnet is the default for Coach chat and meal photos (c6).
func TestDefaultModelIsSonnetForChatAndPhotos(t *testing.T) {
	if DefaultAnthropicModel != "claude-sonnet-5" {
		t.Fatalf("default model %q, want claude-sonnet-5", DefaultAnthropicModel)
	}
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, _ := wiredMeter(t, fake)
	if _, err := NewAnthropic("test-only-key", "", m).Respond(context.Background(), coachRequest()); err != nil {
		t.Fatal(err)
	}
	if len(fake.models) != 1 || fake.models[0] != "claude-sonnet-5" {
		t.Fatalf("models sent %v, want claude-sonnet-5", fake.models)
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
}

// At the hard cap, nothing is sent and the caller gets the Settings sentence.
func TestHardCapRefusesBeforeAnySendWithSentence(t *testing.T) {
	fake := &recordingProvider{reply: message("end_turn", `[{"type":"text","text":"ok"}]`)}
	m, database := wiredMeter(t, fake)
	if _, err := database.Exec(`INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, settled_micro, created_at)
		VALUES ('seed', 'seed', 'anthropic', 'claude-sonnet-5', 'normal', 'settled', ?, ?, ?)`,
		spendmeter.HardCapMicro, spendmeter.HardCapMicro,
		clock.FormatInstant(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))); err != nil {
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
