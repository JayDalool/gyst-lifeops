package secretary_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// ---- test support ----------------------------------------------------------------

type logRec struct {
	msg   string
	attrs map[string]any
}

// captureHandler holds every slog record, so a test can say what was logged.
type captureHandler struct {
	mu   sync.Mutex
	recs []logRec
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *captureHandler) WithGroup(string) slog.Handler            { return h }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	rec := logRec{msg: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool { rec.attrs[a.Key] = a.Value.Any(); return true })
	h.mu.Lock()
	h.recs = append(h.recs, rec)
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) all() []logRec {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.recs)
}

func (h *captureHandler) events(name string) int {
	n := 0
	for _, r := range h.all() {
		if r.attrs["event"] == name {
			n++
		}
	}
	return n
}

func captureLogs(t *testing.T) *captureHandler {
	t.Helper()
	old := slog.Default()
	h := &captureHandler{}
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return h
}

type toolCall struct{ name, input string }

// countingProvider imitates a vendor's tool loop: it sends a request, runs the
// tools the model asked for with the turn's context, then sends the next
// request with the same context, as anthropic.go and openai.go do. A cancelled
// context sends nothing, as the HTTP client refuses it. requests holds
// everything each request carried.
type countingProvider struct {
	mu       sync.Mutex
	requests []string
}

func (p *countingProvider) send(ctx context.Context, body string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	p.requests = append(p.requests, body)
	p.mu.Unlock()
	return nil
}

func (p *countingProvider) respond(ctx context.Context, req healthcoach.Request, steps ...[]toolCall) error {
	sent := req.System
	for _, m := range req.History {
		sent += "\n" + m.Text
	}
	byName := map[string]healthcoach.Tool{}
	for _, tool := range req.Tools {
		byName[tool.Name] = tool
	}
	for _, step := range steps {
		if err := p.send(ctx, sent); err != nil {
			return err
		}
		for _, c := range step {
			out, err := byName[c.name].Run(ctx, json.RawMessage(c.input))
			if err != nil {
				out = `{"error":"` + err.Error() + `"}`
			}
			sent += "\n" + out
		}
	}
	return p.send(ctx, sent)
}

func (p *countingProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *countingProvider) sentAnywhere(needle string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.requests {
		if strings.Contains(r, needle) {
			return true
		}
	}
	return false
}

// staticTool is a test-only tool with a fixed answer; runs counts its inner Run.
func staticTool(name, out string, runs *int) healthcoach.Tool {
	return healthcoach.Tool{Name: name, Description: name, Run: func(context.Context, json.RawMessage) (string, error) {
		if runs != nil {
			*runs++
		}
		return out, nil
	}}
}

// namedHealth answers with food, workout and exercise names chosen by the test.
type namedHealth struct {
	secretarytest.FakeHealth
	foods     []string
	workouts  []string
	exercises []string
}

func (h namedHealth) FoodProducts() (any, error) {
	rows := []any{map[string]any{"name": "Rolled oats", "kcal": 380}}
	for _, f := range h.foods {
		rows = append(rows, map[string]any{"name": f, "kcal": 100})
	}
	return map[string]any{"foods": rows}, nil
}

func (h namedHealth) RecentWorkouts(int) (any, error) {
	rows := []any{map[string]any{"title": "Push day", "exercises": []any{map[string]any{"name": "Bench Press"}}}}
	for _, w := range h.workouts {
		rows = append(rows, map[string]any{"title": w, "exercises": []any{map[string]any{"name": "Row"}}})
	}
	for _, x := range h.exercises {
		rows = append(rows, map[string]any{"title": "Pull day", "exercises": []any{map[string]any{"name": "Chin up"}, map[string]any{"name": x}}})
	}
	return map[string]any{"workouts": rows}, nil
}

func namedCatalogue(t *testing.T, e *secretarytest.Env, h namedHealth) *secretary.Catalogue {
	t.Helper()
	cat, err := secretary.New(secretary.Deps{Service: e.Svc, Health: h, Budget: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Wait)
	return cat
}

func addTask(t *testing.T, e *secretarytest.Env, title, due, remind string) {
	t.Helper()
	task := models.Task{Title: title, Category: "personal", Priority: "medium", Status: "pending", DueDate: due, RepeatType: "none", ReminderTime: remind}
	if err := e.Svc.Repo.CreateTask(&task); err != nil {
		t.Fatal(err)
	}
}

func addProject(t *testing.T, e *secretarytest.Env, name string) {
	t.Helper()
	p := models.Project{Name: name, Status: "active"}
	if err := e.Svc.Repo.CreateProject(&p); err != nil {
		t.Fatal(err)
	}
}

func addCourseBlock(t *testing.T, e *secretarytest.Env, course, title string) {
	t.Helper()
	c := models.Course{Name: course, Provider: "Example School", Status: "active"}
	if err := e.Svc.Repo.CreateCourse(&c); err != nil {
		t.Fatal(err)
	}
	b := models.LearningBlock{CourseID: c.ID, Title: title, BlockType: "lesson", Status: "pending", DueDate: secretarytest.Today}
	if err := e.Svc.Repo.CreateLearningBlock(&b); err != nil {
		t.Fatal(err)
	}
}

func toolOf(t *testing.T, cat *secretary.Catalogue, name string) healthcoach.Tool {
	t.Helper()
	for _, tool := range cat.Tools() {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q is not offered", name)
	return healthcoach.Tool{}
}

func asMap(t *testing.T, out string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, out)
	}
	return m
}

// ---- tests ----------------------------------------------------------------------------

// c1 (point 1) and c9: ids and hashes are not secrets. 200 rows with a UUID, a
// 32-hex row id and a SHA-256 digest pass the gate and come back unchanged.
func TestGateNoHitOnIDsAndHashes(t *testing.T) {
	e := secretarytest.New(t)
	cat := catalogue(t, e)
	var rows []map[string]any
	for i := int64(0); i < 200; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprint("row", i)))
		rows = append(rows, map[string]any{"id": uuidFrom(i), "uuid": seeded(5000+i, 32, hexAlf), "sha": fmt.Sprintf("%x", sum)})
	}
	b, _ := json.Marshal(map[string]any{"rows": rows})
	gated := cat.GateTool(staticTool("ids", string(b), nil))
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	out, err := gated.Run(ctx, nil)
	if err != nil || out != string(b) {
		t.Fatalf("the gate changed or refused ids and hashes: err=%v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("the gate cancelled the turn: %v", context.Cause(ctx))
	}
}

// c9: with every kind planted in a task title, project name, course block title
// and food name, a counting provider records no request that holds one, and the
// turn is not stopped (the filters, not the gate, held them back).
func TestNoPlantedKindReachesProvider(t *testing.T) {
	e := secretarytest.New(t)
	var foods, workouts, exercises []string
	for _, kind := range kindOrder {
		text := planted()[kind]
		addTask(t, e, text, secretarytest.Today, "")
		addProject(t, e, text)
		addCourseBlock(t, e, "Course "+kind, text)
		foods, workouts, exercises = append(foods, text), append(workouts, text), append(exercises, text)
	}
	addTask(t, e, "Buy milk", secretarytest.Today, "")
	e.SeedHevy(e.Svc.Now().Add(-5 * time.Minute))
	cat := namedCatalogue(t, e, namedHealth{foods: foods, workouts: workouts, exercises: exercises})
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	p := &countingProvider{}
	err := p.respond(ctx, healthcoach.Request{System: "rules", History: []healthcoach.Message{{Role: "user", Text: "what is on?"}}, Tools: cat.Tools()},
		[]toolCall{{"list_tasks", `{"limit":20}`}, {"list_projects", `{"limit":30}`}, {"get_courses", `{}`}, {"get_food_products", `{}`}, {"get_recent_workouts", `{}`}})
	if err != nil {
		t.Fatalf("the turn was stopped: %v", context.Cause(ctx))
	}
	if p.count() != 2 {
		t.Fatalf("want 2 requests, got %d", p.count())
	}
	for kind, text := range planted() {
		if p.sentAnywhere(text) {
			t.Errorf("a request carried the %s fixture", kind)
		}
	}
	if !p.sentAnywhere("Buy milk") || !p.sentAnywhere("Rolled oats") {
		t.Error("the ordinary rows must still be sent")
	}
}

// c6: a log line is an event name and a count. No id, kind, text or hash.
func TestGuardLogsCountOnly(t *testing.T) {
	secretary.ResetGuardCounters()
	logs := captureLogs(t)
	e := secretarytest.New(t)
	pl := planted()
	addTask(t, e, pl["api_token"], secretarytest.Today, "")
	addTask(t, e, pl["card_number"], secretarytest.Today, "")
	addTask(t, e, "Buy milk", secretarytest.Today, "")
	cat := catalogue(t, e)
	out, err := secretarytest.Run(t, cat, "list_tasks", `{}`)
	if err != nil || asMap(t, out)["hidden_sensitive"] != float64(2) {
		t.Fatalf("want 2 hidden: %v %s", err, out)
	}
	hist := []healthcoach.Message{{Role: "assistant", Text: pl["otp"]}, {Role: "user", Text: "hello"}}
	if kept, err := secretary.CheckRequest("rules", nil, hist); err != nil || len(kept) != 1 {
		t.Fatalf("history: %v %v", kept, err)
	}
	// The next app day starts a new Catalogue, which logs the day before.
	e.SetNow(secretarytest.Now(e.Svc.Location()).AddDate(0, 0, 1))
	catalogue(t, e)

	skips, daily := logs.events("secretary.guard.skip"), logs.events("secretary.guard.daily")
	if skips != 3 || daily != 1 {
		t.Fatalf("want 3 skip lines and 1 daily, got %d and %d: %+v", skips, daily, logs.all())
	}
	for _, r := range logs.all() {
		if len(r.attrs) != 2 || r.attrs["count"] == nil || (r.attrs["event"] != "secretary.guard.skip" && r.attrs["event"] != "secretary.guard.daily") {
			t.Errorf("a guard log line holds more than an event and a count: %+v", r)
		}
		line := fmt.Sprint(r.msg, r.attrs)
		for kind, text := range pl {
			if strings.Contains(line, text) || strings.Contains(line, kind) {
				t.Errorf("log line names %s: %s", kind, line)
			}
		}
		if r.attrs["event"] == "secretary.guard.skip" && r.attrs["count"] != int64(1) {
			t.Errorf("a skip counts 1, got %v", r.attrs["count"])
		}
		if r.attrs["event"] == "secretary.guard.daily" && r.attrs["count"] != int64(3) {
			t.Errorf("the day's total is 3, got %v", r.attrs["count"])
		}
	}
}

// c11 (v3): the guard stops the turn on a hit it still finds, with or without a gate.
func TestGateWithoutWithGateFailsClosed(t *testing.T) {
	e := secretarytest.New(t)
	secret := planted()["api_token"]
	cal := secretarytest.FakeCalendar{N: 1, Title: func(int) string { return secret }, SyncedAt: e.Svc.Now()}
	cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, cal)
	addTask(t, e, "Buy milk", secretarytest.Today, "")

	// The calendar rows have no filter yet (#237, #240): only the gate holds them.
	out, err := toolOf(t, cat, "get_day_brief").Run(context.Background(), json.RawMessage(`{}`))
	if out != "" || !errors.Is(err, secretary.ErrWithheld) {
		t.Fatalf("want '' and ErrWithheld, got %q %v", out, err)
	}
	if strings.Contains(fmt.Sprint(out, err), secret) {
		t.Error("the fixture came back")
	}
	out, err = toolOf(t, cat, "list_tasks").Run(context.Background(), json.RawMessage(`{}`))
	if err != nil || !strings.Contains(out, "Buy milk") {
		t.Fatalf("a no-hit tool must still return its bytes: %q %v", out, err)
	}
}

func TestGateStopsTurnOnToolHit(t *testing.T) {
	e := secretarytest.New(t)
	cat := catalogue(t, e)
	var hitRuns, laterRuns int
	hit := cat.GateTool(staticTool("hit", `{"rows":[{"note":"`+planted()["api_token"]+`"}]}`, &hitRuns))
	later := cat.GateTool(staticTool("later", `{"ok":true}`, &laterRuns))
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	p := &countingProvider{}
	err := p.respond(ctx, healthcoach.Request{System: "rules", Tools: []healthcoach.Tool{hit, later}},
		[]toolCall{{"hit", `{}`}, {"later", `{}`}}, []toolCall{{"later", `{}`}})
	if err == nil || !errors.Is(context.Cause(ctx), secretary.ErrWithheld) {
		t.Fatalf("the turn must stop with ErrWithheld: err=%v cause=%v", err, context.Cause(ctx))
	}
	if hitRuns != 1 || laterRuns != 0 {
		t.Errorf("the later tool ran its inner Run: hit=%d later=%d", hitRuns, laterRuns)
	}
	if p.count() != 1 {
		t.Errorf("want exactly the one request already sent, got %d", p.count())
	}
	if p.sentAnywhere(planted()["api_token"]) {
		t.Error("the fixture was sent")
	}
}

// c11 (fix 2, v3): the day brief goes into System every turn. The guard reads it
// by rows, so a due-today title near the next section's as_of does not refuse it.
func TestCheckRequestBriefInSystemPasses(t *testing.T) {
	e := secretarytest.New(t)
	for _, title := range []string{"One-time payment", "Set up 2FA", "Renew passport"} {
		addTask(t, e, title, secretarytest.Today, "")
	}
	cat := briefCatalogue(t, e, secretarytest.FakeHealth{}, nil)
	raw, m := build(t, cat, "today")
	if got := m["tasks"].(map[string]any)["titles"].([]any); len(got) != 3 {
		t.Fatalf("the three titles must be in the brief: %v", got)
	}
	rules := "You are the Secretary. Answer briefly, from the tools and the brief."
	if !secretary.Guard(string(raw)) {
		t.Fatalf("the brief read as one text must hit, or the test proves nothing: %s", raw)
	}
	history := []healthcoach.Message{{Role: "user", Text: "What is on today?"}}
	if kept, err := secretary.CheckRequest(rules, raw, history); err != nil || len(kept) != 1 {
		t.Fatalf("a brief of due-today titles must pass: %v %v", kept, err)
	}
	// A planted calendar row (no filter until #237, #240) is refused.
	cal := secretarytest.FakeCalendar{N: 1, Title: func(int) string { return planted()["card_number"] }, SyncedAt: e.Svc.Now()}
	bad, _ := build(t, briefCatalogue(t, e, secretarytest.FakeHealth{}, cal), "today")
	if _, err := secretary.CheckRequest(rules, bad, history); !errors.Is(err, secretary.ErrWithheld) {
		t.Fatalf("a planted calendar row must be refused, got %v", err)
	}
}

// c11 (v3): each History message is its own unit.
func TestCheckRequestHistoryRule(t *testing.T) {
	secretary.ResetGuardCounters()
	logs := captureLogs(t)
	pl := planted()
	msgs := func(texts ...string) []healthcoach.Message {
		var out []healthcoach.Message
		for i, s := range texts {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			out = append(out, healthcoach.Message{Role: role, Text: s})
		}
		return out
	}
	// A number ends one message and a keyword starts the next: both pass.
	h := msgs("my reference is 482913", "verification code of the parcel?", "thanks")
	if kept, err := secretary.CheckRequest("rules", nil, h); err != nil || len(kept) != 3 {
		t.Fatalf("each message is its own unit: %v %v", kept, err)
	}
	// An earlier assistant reply with a fixture is left out whole, counted, order kept.
	h = msgs("hello", pl["api_token"], "what next?", "ok", "and now?")
	kept, err := secretary.CheckRequest("rules", nil, h)
	if err != nil || len(kept) != 4 || kept[0].Text != "hello" || kept[1].Text != "what next?" || kept[3].Text != "and now?" {
		t.Fatalf("the hit message must be left out and the rest kept in order: %+v %v", kept, err)
	}
	// One past reply that names a 2FA task next to a date does not lock the conversation.
	h = msgs("what is due?", "Set up 2FA is due 2026-12-14.", "ok, thanks")
	if kept, err = secretary.CheckRequest("rules", nil, h); err != nil || len(kept) != 2 {
		t.Fatalf("one past reply must not lock the turn: %+v %v", kept, err)
	}
	if n := logs.events("secretary.guard.skip"); n != 2 {
		t.Errorf("each left-out message counts once, got %d", n)
	}
	// The current question with a fixture is refused.
	h = msgs("hello", "hi", pl["card_number"])
	if _, err = secretary.CheckRequest("rules", nil, h); !errors.Is(err, secretary.ErrOwnWords) {
		t.Fatalf("a current question with a fixture must be ErrOwnWords, got %v", err)
	}
	// The rules text is server text: a hit is a bug and refuses the turn.
	for _, kind := range kindOrder {
		if _, err := secretary.CheckRequest("rules "+pl[kind], nil, msgs("hi")); !errors.Is(err, secretary.ErrWithheld) {
			t.Errorf("a %s fixture in the rules text must refuse, got %v", kind, err)
		}
	}
	for name, rules := range map[string]string{"over 1 MB": strings.Repeat("a", 1<<20+1), "invalid UTF-8": "rules \xff\xfe"} {
		if _, err := secretary.CheckRequest(rules, nil, msgs("hi")); !errors.Is(err, secretary.ErrWithheld) {
			t.Errorf("%s in the rules text must refuse, got %v", name, err)
		}
	}
}

// c9/c11 (v3): the question Jay typed.
func TestCheckTextOwnWords(t *testing.T) {
	secretary.ResetGuardCounters()
	logs := captureLogs(t)
	e := secretarytest.New(t)
	before := secretarytest.DumpTables(t, e.DB)
	for kind, text := range planted() {
		err := secretary.CheckText("please remember " + text)
		if !errors.Is(err, secretary.ErrOwnWords) || err.Error() != "That looked like a key, code or card number, so it wasn't sent or saved. Ask again without it." {
			t.Errorf("%s: want ErrOwnWords with its fixed sentence, got %v", kind, err)
		}
	}
	for _, ok := range []string{"Set up 2FA", "Renew passport", "One-time payment", "what is due in 2026?"} {
		if err := secretary.CheckText(ok); err != nil {
			t.Errorf("%q must pass, got %v", ok, err)
		}
	}
	if recs := logs.all(); len(recs) != 0 {
		t.Errorf("a question logs nothing, got %+v", recs)
	}
	if changed := secretarytest.Changed(before, secretarytest.DumpTables(t, e.DB)); len(changed) != 0 {
		t.Errorf("a refused question writes nothing, but %v changed", changed)
	}
}

// c9 regression: every tool, on the seeded data, passes the gate with nothing hidden.
func TestGuardNoHitOnSeededToolOutputs(t *testing.T) {
	e := secretarytest.New(t)
	e.SeedTasks()
	e.SeedProjects()
	e.SeedCourses()
	e.SeedHevy(e.Svc.Now().Add(-5 * time.Minute))
	cat := catalogue(t, e)
	ctx, cancel := secretary.WithGate(context.Background())
	defer cancel(nil)
	inputs := map[string][]string{"list_tasks": {`{"scope":"late"}`, `{"scope":"today"}`, `{"scope":"week"}`, `{"scope":"no_date"}`}, "list_projects": {`{"state":"all"}`}}
	for _, tool := range cat.Tools() {
		in := inputs[tool.Name]
		if in == nil {
			in = []string{`{}`}
		}
		for _, input := range in {
			out, err := tool.Run(ctx, json.RawMessage(input))
			if err != nil {
				t.Errorf("%s %s: %v", tool.Name, input, err)
			}
			if strings.Contains(out, "hidden_sensitive") {
				t.Errorf("%s %s hid something: %s", tool.Name, input, out)
			}
		}
	}
	if ctx.Err() != nil {
		t.Errorf("the seeded outputs stopped the turn: %v", context.Cause(ctx))
	}
}

// GYST-313: a withheld answer names the tool or request part and the guard's
// kind, never the row's text, so the owner can find the row to fix.
func TestWithheldNamesTheRowKindNotItsText(t *testing.T) {
	e := secretarytest.New(t)
	cat := catalogue(t, e)
	secret := planted()["api_token"]
	check := func(t *testing.T, err error, source string) {
		t.Helper()
		if !errors.Is(err, secretary.ErrWithheld) {
			t.Fatalf("want ErrWithheld, got %v", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, source) || !strings.Contains(msg, "api_token") {
			t.Errorf("the sentence must name %q and the kind: %q", source, msg)
		}
		if strings.Contains(msg, secret) || strings.Contains(msg, "Synthetic") {
			t.Errorf("the row text came back: %q", msg)
		}
	}
	t.Run("tool", func(t *testing.T) {
		hit := cat.GateTool(staticTool("get_day_brief", `{"events":[{"title":"Synthetic event `+secret+`"}]}`, nil))
		_, err := hit.Run(context.Background(), json.RawMessage(`{}`))
		check(t, err, "tool get_day_brief")
	})
	t.Run("day brief", func(t *testing.T) {
		_, err := secretary.CheckRequest("rules", []byte(`{"events":[{"title":"Synthetic event `+secret+`"}]}`), nil)
		check(t, err, "day brief")
	})
}

// GYST-342: the real list_mail tool, with a made-up message whose subject holds a
// planted key, answers "Withheld by tool list_mail: <kind>." and nothing of the row.
func TestListMailWithheldNamesToolAndKind(t *testing.T) {
	e := secretarytest.New(t)
	secret := planted()["api_token"]
	l := &fakeLister{
		rows: []secretary.MailHeader{{Sender: "Synthetic Sender", Subject: "Synthetic subject " + secret, Received: e.Svc.Now(), Unread: true}},
		at:   e.Svc.Now(),
	}
	cat := listCatalogue(t, e, l, func() bool { return true }, nil)
	out, err := toolOf(t, cat, "list_mail").Run(context.Background(), json.RawMessage(`{}`))
	if out != "" || !errors.Is(err, secretary.ErrWithheld) {
		t.Fatalf("want '' and ErrWithheld, got %q %v", out, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "Withheld by tool list_mail: api_token.") {
		t.Errorf("the sentence must name the tool and the kind: %q", msg)
	}
	if strings.Contains(msg, secret) || strings.Contains(msg, "Synthetic") {
		t.Errorf("the row text came back: %q", msg)
	}
}
