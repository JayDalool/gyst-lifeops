package secretary_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// GYST-255 fix round (two REQUEST_CHANGES reviews at b29f5db). Every fixture
// here is invented.

// richHealth answers with food rows (name, serving, notes) and workout rows
// chosen by the test, so a fixture can sit in any text field.
type richHealth struct {
	secretarytest.FakeHealth
	foods    []map[string]any
	workouts []map[string]any
}

func (h richHealth) FoodProducts() (any, error) {
	rows := []any{map[string]any{"name": "Rolled oats", "serving": "40 g", "notes": "plain"}}
	for _, f := range h.foods {
		rows = append(rows, f)
	}
	return map[string]any{"foods": rows}, nil
}

func (h richHealth) RecentWorkouts(int) (any, error) {
	rows := []any{map[string]any{"title": "Push day", "exercises": []any{map[string]any{"name": "Bench Press"}}}}
	for _, w := range h.workouts {
		rows = append(rows, w)
	}
	return map[string]any{"workouts": rows}, nil
}

func richCatalogue(t *testing.T, e *secretarytest.Env, h richHealth) *secretary.Catalogue {
	t.Helper()
	cat, err := secretary.New(secretary.Deps{Service: e.Svc, Health: h, Budget: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Wait)
	return cat
}

// multiline is the five-line fictional recovery fixture, with real newlines.
const multiline = "A1B2C3D4\nE5F6G7H8\nJ9K0L1M2\nN3P4Q5R6\nS7T8U9V0"

// stringOnly are texts that hit as a plain string but not once a row holds them
// as escaped JSON: the first and last lines carry JSON punctuation, and an
// escaped newline or tab is no whitespace between two words.
func stringOnly() map[string]string {
	return map[string]string{
		"five lines":       multiline,
		"seed newline":     "the seed\nphrase",
		"seed tab":         "the seed\tphrase",
		"recovery newline": "your recovery\nkey",
	}
}

// c9/c11 (fix 1): a health row is checked as each original string and as the
// encoded row, so JSON framing and escaped whitespace cannot hide a fixture.
func TestHealthRowsCheckOriginalStrings(t *testing.T) {
	for name, text := range stringOnly() {
		if !secretary.Guard(text) {
			t.Fatalf("%s: the fixture must hit alone", name)
		}
		row, _ := json.Marshal(map[string]any{"name": text})
		if secretary.Guard(string(row)) {
			t.Fatalf("%s: the encoded row must not hit, or the test proves nothing: %s", name, row)
		}
	}
	fields := []struct {
		field, tool string
		health      func(text string) richHealth
	}{
		{"food name", "get_food_products", func(s string) richHealth {
			return richHealth{foods: []map[string]any{{"name": s, "serving": "1 cup", "notes": "x"}}}
		}},
		{"food note", "get_food_products", func(s string) richHealth {
			return richHealth{foods: []map[string]any{{"name": "Granola", "serving": "1 cup", "notes": s}}}
		}},
		{"workout title", "get_recent_workouts", func(s string) richHealth {
			return richHealth{workouts: []map[string]any{{"title": s, "exercises": []any{map[string]any{"name": "Row"}}}}}
		}},
		{"exercise name", "get_recent_workouts", func(s string) richHealth {
			return richHealth{workouts: []map[string]any{{"title": "Pull day", "exercises": []any{map[string]any{"name": "Chin up"}, map[string]any{"name": s}}}}}
		}},
	}
	for _, f := range fields {
		for name, text := range stringOnly() {
			t.Run(f.field+"/"+name, func(t *testing.T) {
				e := secretarytest.New(t)
				e.SeedHevy(e.Svc.Now().Add(-5 * time.Minute))
				cat := richCatalogue(t, e, f.health(text))
				ctx, cancel := secretary.WithGate(context.Background())
				defer cancel(nil)
				p := &countingProvider{}
				err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: cat.Tools()}, []toolCall{{f.tool, `{}`}})
				if err != nil {
					t.Fatalf("the turn was stopped, so the filter did not hide the row: %v", context.Cause(ctx))
				}
				out := p.requests[len(p.requests)-1]
				if !strings.Contains(out, `"hidden_sensitive":1`) {
					t.Errorf("hidden_sensitive missing: %s", out)
				}
				if p.sentAnywhere(text) || p.sentAnywhere(strings.NewReplacer("\n", `\n`, "\t", `\t`).Replace(text)) {
					t.Error("a request carried the fixture")
				}
				if !(strings.Contains(out, "Rolled oats") || strings.Contains(out, "Push day")) {
					t.Errorf("the unaffected neighbour is gone: %s", out)
				}
			})
		}
	}
}

// c11 (fix 1): the final gate, on its own, reads each decoded string too.
func TestFinalGateChecksOriginalStrings(t *testing.T) {
	e := secretarytest.New(t)
	cat := catalogue(t, e)
	for name, text := range stringOnly() {
		for _, key := range []string{"name", "notes", "title"} {
			body, _ := json.Marshal(map[string]any{"rows": []any{map[string]any{key: text}}})
			ctx, cancel := secretary.WithGate(context.Background())
			out, err := cat.GateTool(staticTool("t", string(body), nil)).Run(ctx, json.RawMessage(`{}`))
			if out != "" || !errors.Is(err, secretary.ErrWithheld) || !errors.Is(context.Cause(ctx), secretary.ErrWithheld) {
				t.Errorf("%s/%s: want a withheld result and a cancelled turn, got %q %v", name, key, out, err)
			}
			cancel(nil)
		}
	}
}

// c9 (fix 1): every fixture of every kind, not only the first, stays out of the
// requests; the turn goes on and the ordinary row is sent.
func TestNoHitFixtureReachesProvider(t *testing.T) {
	e := secretarytest.New(t)
	var foods []map[string]any
	var texts []string
	for _, kind := range kindOrder {
		for _, h := range fixtures()[kind].Hits {
			texts = append(texts, h)
			foods = append(foods, map[string]any{"name": "Item", "serving": "1", "notes": h})
			addTask(t, e, h, secretarytest.Today, "")
		}
	}
	addTask(t, e, "Buy milk", secretarytest.Today, "")
	cat := richCatalogue(t, e, richHealth{foods: foods})
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	p := &countingProvider{}
	if err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: cat.Tools()},
		[]toolCall{{"list_tasks", `{"limit":100}`}, {"get_food_products", `{}`}}); err != nil {
		t.Fatalf("the turn was stopped: %v", context.Cause(ctx))
	}
	for _, text := range texts {
		enc, _ := json.Marshal(text)
		if p.sentAnywhere(text) || p.sentAnywhere(string(enc[1:len(enc)-1])) {
			t.Errorf("a request carried %q", text)
		}
	}
	if !p.sentAnywhere("Buy milk") || !p.sentAnywhere("Rolled oats") {
		t.Error("the ordinary rows must still be sent")
	}
}

// c10/c11 (fix 2): invalid UTF-8 is a hit before decoding or marshalling can
// repair it into U+FFFD.
func TestInvalidUTF8StopsTheTurn(t *testing.T) {
	bad := "x\xffy"
	t.Run("brief", func(t *testing.T) {
		brief := []byte(`{"tasks":{"titles":["` + bad + `"]}}`)
		if _, err := secretary.CheckRequest("rules", brief, nil); !errors.Is(err, secretary.ErrWithheld) {
			t.Fatalf("want ErrWithheld, got %v", err)
		}
	})
	t.Run("tool result", func(t *testing.T) {
		e := secretarytest.New(t)
		cat := catalogue(t, e)
		ctx, cancel := secretary.WithGate(context.Background())
		defer cancel(nil)
		p := &countingProvider{}
		tool := cat.GateTool(staticTool("t", `{"rows":[{"note":"`+bad+`"}]}`, nil))
		err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: []healthcoach.Tool{tool}}, []toolCall{{"t", `{}`}})
		if err == nil || !errors.Is(context.Cause(ctx), secretary.ErrWithheld) || p.count() != 1 {
			t.Fatalf("want a cancelled turn and one request: err=%v cause=%v n=%d", err, context.Cause(ctx), p.count())
		}
	})
	t.Run("counted food row", func(t *testing.T) {
		e := secretarytest.New(t)
		cat := richCatalogue(t, e, richHealth{foods: []map[string]any{{"name": "Oat" + bad, "serving": "1", "notes": "x"}}})
		out, err := secretarytest.Run(t, cat, "get_food_products", `{}`)
		if err != nil || asMap(t, out)["hidden_sensitive"] != float64(1) || !strings.Contains(out, "Rolled oats") || strings.Contains(out, "Oat") {
			t.Fatalf("want one hidden row and the neighbour kept: %v %s", err, out)
		}
	})
	t.Run("hevy exercise", func(t *testing.T) {
		e := secretarytest.New(t)
		e.SeedHevy(e.Svc.Now().Add(-5 * time.Minute))
		w := map[string]any{"title": "Pull day", "exercises": []any{map[string]any{"name": "Curl" + bad}}}
		cat := richCatalogue(t, e, richHealth{workouts: []map[string]any{w}})
		out, err := secretarytest.Run(t, cat, "get_recent_workouts", `{}`)
		if err != nil || asMap(t, out)["hidden_sensitive"] != float64(1) || !strings.Contains(out, "Push day") || strings.Contains(out, "Curl") {
			t.Fatalf("want one hidden workout and the neighbour kept: %v %s", err, out)
		}
	})
	t.Run("a field outside a list stops the turn", func(t *testing.T) {
		e := secretarytest.New(t)
		h := invalidTodayHealth{}
		cat, err := secretary.New(secretary.Deps{Service: e.Svc, Health: h, Budget: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		out, err := toolOf(t, cat, "get_health_today").Run(context.Background(), json.RawMessage(`{}`))
		if out != "" || !errors.Is(err, secretary.ErrWithheld) {
			t.Fatalf("want ErrWithheld, got %q %v", out, err)
		}
	})
}

type invalidTodayHealth struct{ secretarytest.FakeHealth }

type todayRow struct {
	Note string `json:"note"`
}

func (invalidTodayHealth) Today() (any, error) { return todayRow{Note: "a\xffb"}, nil }

// c10/c11 (fix 2): a structured input is rejected when it is malformed, has
// trailing data or repeats a key, and every key is read, also the keys of
// containers.
func TestStructuredInputIsStrict(t *testing.T) {
	secret := planted()["api_token"]
	cases := map[string]string{
		"container key":  `{"` + secret + `":{"x":1}}`,
		"scalar key":     `{"` + secret + `":1}`,
		"overwritten":    `{"note":"` + secret + `","note":"fine"}`,
		"duplicate safe": `{"note":"a","note":"b"}`,
		"malformed":      `{"a":1,`,
		"trailing":       `{"a":1}{"b":2}`,
		"trailing text":  `{"a":1} tail`,
		"array dup":      `[{"k":"` + secret + `","k":1}]`,
	}
	for name, brief := range cases {
		if _, err := secretary.CheckRequest("rules", []byte(brief), nil); !errors.Is(err, secretary.ErrWithheld) {
			t.Errorf("brief %s: want ErrWithheld, got %v", name, err)
		}
		e := secretarytest.New(t)
		cat := catalogue(t, e)
		ctx, cancel := secretary.WithGate(context.Background())
		out, err := cat.GateTool(staticTool("t", brief, nil)).Run(ctx, json.RawMessage(`{}`))
		if out != "" || !errors.Is(err, secretary.ErrWithheld) || context.Cause(ctx) == nil {
			t.Errorf("tool %s: want a withheld result and a cancelled turn, got %q %v", name, out, err)
		}
		cancel(nil)
	}
	// A plain, well-formed document still passes.
	if _, err := secretary.CheckRequest("rules", []byte(`{"a":[1,2,{"b":"fine"}]}`), nil); err != nil {
		t.Errorf("a clean document must pass: %v", err)
	}
}

// c9/c11 (fix 3): a benign workout titled like a keyword, next to its date, is
// left out of the brief with a count; the brief then passes CheckRequest and the
// get_day_brief tool does not stop the turn.
func TestBriefTrainingChecksTheAssembledRow(t *testing.T) {
	e := secretarytest.New(t)
	day := e.Svc.Now().AddDate(0, 0, -1)
	entries := []models.TrainingEntry{{ID: "w1", Kind: "workout", Title: "Set up 2FA", StartedAt: day, EndedAt: day.Add(time.Hour)}}
	if err := e.Svc.Repo.SaveTraining("hevy", entries, e.Svc.Now().Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, nil)
	raw, m := build(t, cat, "today")
	last := m["training"].(map[string]any)["last"].(map[string]any)
	if last["hidden_sensitive"] != float64(1) || last["title"] != nil || last["date"] != nil {
		t.Errorf("training.last: %v", last)
	}
	if _, err := secretary.CheckRequest("rules", raw, []healthcoach.Message{{Role: "user", Text: "hi"}}); err != nil {
		t.Fatalf("the brief must pass CheckRequest: %v", err)
	}
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	p := &countingProvider{}
	if err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: cat.Tools()}, []toolCall{{"get_day_brief", `{}`}}); err != nil {
		t.Fatalf("the turn was stopped: %v", context.Cause(ctx))
	}
	if p.count() != 2 {
		t.Errorf("want 2 requests, got %d", p.count())
	}
}

// c11 (fix 7): an unexpected inner error never reaches the next request. A fixed
// tool error does, a panic becomes a controlled failure, and both stop the turn
// only when unexpected.
func TestUnexpectedToolErrorsAreContained(t *testing.T) {
	e := secretarytest.New(t)
	cat := catalogue(t, e)
	marker := "fictional-marker-" + mixedRun(9, 12)
	boom := func(err error, doPanic bool) healthcoach.Tool {
		return healthcoach.Tool{Name: "boom", Description: "boom", Run: func(context.Context, json.RawMessage) (string, error) {
			if doPanic {
				panic(marker)
			}
			return "", err
		}}
	}
	for name, tool := range map[string]healthcoach.Tool{
		"error":         boom(fmt.Errorf("db failed for %s", marker), false),
		"wrapped fixed": boom(fmt.Errorf("%s: %w", marker, errors.New("data unavailable")), false),
		"panic":         boom(nil, true),
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			ctx, cancel := secretary.WithGate(context.Background())
			defer cancel(nil)
			p := &countingProvider{}
			err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: []healthcoach.Tool{cat.GateTool(tool)}}, []toolCall{{"boom", `{}`}})
			if err == nil || context.Cause(ctx) == nil {
				t.Fatalf("the turn must stop: %v", err)
			}
			if p.count() != 1 || p.sentAnywhere(marker) {
				t.Errorf("the marker reached a request or one went out: n=%d", p.count())
			}
			if strings.Contains(fmt.Sprint(logs.all()), marker) {
				t.Error("the marker reached a log")
			}
		})
	}
	// A fixed tool error is safe: it passes unchanged and the turn goes on.
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	p := &countingProvider{}
	err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: cat.Tools()}, []toolCall{{"list_tasks", `{"scope":"nope"}`}})
	if err != nil || p.count() != 2 || !p.sentAnywhere("invalid scope") {
		t.Fatalf("a fixed tool error must pass and the turn go on: %v n=%d", err, p.count())
	}
}
