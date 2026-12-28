package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/spendmeter"
)

// GYST-256: the Secretary page, its provider and its switch. Every value is
// fictional; the "network" is a fake behind the real spend meter.

const secCard = "4111 1111 1111 1111" // a public card test number

type secNet struct {
	mu      sync.Mutex
	replies []string
	bodies  []string
}

func (n *secNet) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(req.Body)
	n.mu.Lock()
	n.bodies = append(n.bodies, string(raw))
	reply := n.replies[min(len(n.bodies)-1, len(n.replies)-1)]
	n.mu.Unlock()
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
}

func (n *secNet) count() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.bodies) }

func secMsg(stop, content string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"` + stop + `","content":` + content + `,"usage":{"input_tokens":1,"output_tokens":1}}`
}

func secText(s string) string {
	b, _ := json.Marshal(s)
	return secMsg("end_turn", `[{"type":"text","text":`+string(b)+`}]`)
}

func secTool(name string) string {
	return secMsg("tool_use", `[{"type":"tool_use","id":"tu_1","name":"`+name+`","input":{}}]`)
}

type secFixture struct {
	t      *testing.T
	env    *secretarytest.Env
	h      *Handler
	net    *secNet
	cookie *http.Cookie
	logs   *bytes.Buffer
	ledger *spendmeter.Ledger
	clk    time.Time
}

// newSecFixture builds a handler on a pinned clock and migrated database with the
// Secretary's provider behind the real meter. The switch is off, as shipped.
func newSecFixture(t *testing.T, replies ...string) *secFixture {
	t.Helper()
	env := secretarytest.New(t)
	h := New(env.Svc, "../../web/templates")
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h.Auth = services.AuthConfig{PasswordHash: string(hash)}
	f := &secFixture{t: t, env: env, h: h, net: &secNet{replies: replies}, logs: &bytes.Buffer{}, clk: env.Svc.Now()}
	h.Logger = slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.Service.AIKeyPath = t.TempDir() + "/ai_settings.key"
	f.ledger = spendmeter.NewLedger(env.DB, env.Svc.Clock)
	h.Ledger = f.ledger
	meter := &spendmeter.Meter{Ledger: f.ledger, Next: f.net}
	h.Meter = meter
	h.SecretaryProvider = h.newSecretaryProvider("test-only-key-fictional", meter)
	// The rate gap reads this clock: each call to it is 10 seconds after the last.
	h.Assistant = assistant.New(env.Svc.Repo, func() time.Time { f.clk = f.clk.Add(10 * time.Second); return f.clk })
	h.Assistant.Approvals = h.Approvals
	f.cookie = signIn(t, h)
	return f
}

func (f *secFixture) on() {
	f.t.Helper()
	if err := f.env.Svc.Repo.SetSecretaryEnabled(true, f.env.Svc.Now()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *secFixture) do(method, path string, form url.Values, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	f.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.AddCookie(f.cookie)
	req = req.WithContext(context.WithValue(req.Context(), requestIDKey{}, "0a1b2c3d4e5f6071"))
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(rec, req)
	return rec
}

func (f *secFixture) ask(q string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, "/assistant", url.Values{"q": {q}})
}

func (f *secFixture) page() string {
	f.t.Helper()
	rec := f.do(http.MethodGet, "/assistant", nil)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET /assistant = %d", rec.Code)
	}
	return rec.Body.String()
}

func (f *secFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.env.DB.QueryRow(query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *secFixture) switchForm(action, password string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, "/settings/secretary", url.Values{"action": {action}, "password": {password}})
}

// lastToolResult is the text of the tool_result the model got in request n.
func (n *secNet) lastToolResult(i int) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal([]byte(n.bodies[i]), &req)
	return string(req.Messages[len(req.Messages)-1])
}

// c1: one question per area is answered from that area's own data, through the
// read-only tools, with a "Looked at" line.
func TestAssistantAnswersPerArea(t *testing.T) {
	areas := []struct{ tool, label, marker string }{
		{"list_tasks", "Tasks", "water the plants"},
		{"list_projects", "Projects", ""},
		{"get_courses", "Prayer times", ""}, // placeholder replaced below
		{"get_prayer_times", "Prayer times", "fajr"},
		{"get_health_today", "Health today", "calories_kcal"},
		{"get_training_summary", "Training summary", "chest"},
	}
	areas[2] = struct{ tool, label, marker string }{"get_courses", "Courses", "Intro to Pottery"}
	for _, a := range areas {
		t.Run(a.tool, func(t *testing.T) {
			f := newSecFixture(t, secTool(a.tool), secText("Here is what I found."))
			f.on()
			f.env.SeedTasks()
			pr := f.env.SeedProjects()
			f.env.SeedCourses()
			f.env.SeedHevy(f.env.Svc.Now().Add(-5 * time.Minute))
			marker := a.marker
			if a.tool == "list_projects" {
				if err := f.env.DB.QueryRow(`SELECT name FROM projects WHERE id = ?`, pr.Public).Scan(&marker); err != nil {
					t.Fatal(err)
				}
			}
			if rec := f.ask("Question for " + a.tool); rec.Code != http.StatusSeeOther {
				t.Fatalf("POST = %d: %s", rec.Code, rec.Body.String())
			}
			if f.net.count() != 2 {
				t.Fatalf("requests %d, want 2", f.net.count())
			}
			if res := strings.ToLower(f.net.lastToolResult(1)); !strings.Contains(res, strings.ToLower(marker)) {
				t.Fatalf("the tool result the model got does not hold %q: %s", marker, res)
			}
			page := f.page()
			wantAll(t, page, "Here is what I found.", "Looked at: "+a.label)
		})
	}
}

// c11: one question over HTTP changes only the chat, the ledger, the stale
// reservations and the caller's sign-in row.
func TestAssistantWritesOnlyAllowed(t *testing.T) {
	f := newSecFixture(t, secTool("list_tasks"), secText("Done."))
	f.on()
	f.env.SeedTasks()
	before := secretarytest.DumpTables(t, f.env.DB)
	if rec := f.ask("what is due"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d", rec.Code)
	}
	allowed := map[string]bool{"assistant_turns": true, "ai_spend_ledger": true, "sessions": true}
	for _, name := range secretarytest.Changed(before, secretarytest.DumpTables(t, f.env.DB)) {
		if !allowed[name] {
			t.Errorf("table %s changed", name)
		}
	}
	if f.count(`SELECT COUNT(*) FROM assistant_turns`) != 2 || f.count(`SELECT COUNT(*) FROM ai_spend_ledger`) != f.net.count() {
		t.Fatal("rows do not match: want 2 turns and one ledger row per request")
	}
	if f.count(`SELECT COUNT(*) FROM audit_events WHERE action LIKE 'settings.secretary%'`) != 0 {
		t.Fatal("a question wrote an audit row")
	}
}

// c11 and c6: the switch changes only its own row and one audit row per try, and
// makes no AI request.
func TestSecretarySwitchWrites(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	step := func(action, password string, wantCode int, wantAction string) {
		t.Helper()
		// The login throttle counts a wrong password; a fresh limiter per try keeps
		// each step about the switch, not about the throttle.
		f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
		before := secretarytest.DumpTables(t, f.env.DB)
		auditBefore := f.count(`SELECT COUNT(*) FROM audit_events`)
		if rec := f.switchForm(action, password); rec.Code != wantCode {
			t.Fatalf("%s: code %d, want %d", action, rec.Code, wantCode)
		}
		changed := secretarytest.Changed(before, secretarytest.DumpTables(t, f.env.DB))
		allowed := map[string]bool{"secretary_switch": true, "audit_events": true, "sessions": true}
		for _, name := range changed {
			if !allowed[name] {
				t.Errorf("%s changed table %s", action, name)
			}
		}
		if got := f.count(`SELECT COUNT(*) FROM audit_events`); got != auditBefore+1 {
			t.Errorf("%s wrote %d audit rows, want 1", action, got-auditBefore)
		}
		if f.count(`SELECT COUNT(*) FROM audit_events WHERE action = ?`, wantAction) == 0 {
			t.Errorf("%s: no %s row", action, wantAction)
		}
	}
	step("on", "wrong password", http.StatusUnauthorized, "reauth.failed")
	if on, _ := f.env.Svc.Repo.SecretaryEnabled(); on {
		t.Fatal("a wrong password turned it on")
	}
	step("on", testPassword, http.StatusSeeOther, "settings.secretary.on")
	if on, _ := f.env.Svc.Repo.SecretaryEnabled(); !on {
		t.Fatal("not on")
	}
	step("off", testPassword, http.StatusSeeOther, "settings.secretary.off")
	if on, _ := f.env.Svc.Repo.SecretaryEnabled(); on {
		t.Fatal("not off")
	}
	if f.net.count() != 0 || f.count(`SELECT COUNT(*) FROM ai_spend_ledger`) != 0 {
		t.Fatal("the switch made an AI request")
	}
	if rec := f.do(http.MethodPost, "/settings/secretary", url.Values{"action": {"maybe"}, "password": {testPassword}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown action = %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/settings/secretary", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET switch = %d", rec.Code)
	}
}

func TestSecretarySwitchNeedsPassword(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	for _, pw := range []string{"", "nope"} {
		f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
		if rec := f.switchForm("on", pw); rec.Code != http.StatusUnauthorized {
			t.Fatalf("password %q = %d", pw, rec.Code)
		}
	}
	if on, _ := f.env.Svc.Repo.SecretaryEnabled(); on {
		t.Fatal("on without the password")
	}
	rec := f.do(http.MethodPost, "/settings/secretary", url.Values{"action": {"on"}, "password": {testPassword}}, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site switch = %d", rec.Code)
	}
}

// c6: off by default, off means the page says so and no AI call is made; a
// switch read before every request; works when the environment manages AI.
func TestAssistantMissingSwitchRowIsOff(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	wantAll(t, f.page(), "The Secretary is off")
	rec := f.ask("hello")
	if rec.Code != http.StatusConflict || !strings.Contains(html.UnescapeString(rec.Body.String()), assistant.ErrOff.Error()) {
		t.Fatalf("POST while off = %d", rec.Code)
	}
	if f.net.count() != 0 || f.count(`SELECT COUNT(*) FROM assistant_turns`) != 0 {
		t.Fatal("a call or a row while off")
	}
}

func TestSwitchWorksWhenEnvManaged(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.h.AIEnvManaged = true
	if rec := f.switchForm("on", testPassword); rec.Code != http.StatusSeeOther {
		t.Fatalf("switch while env-managed = %d", rec.Code)
	}
	if on, _ := f.env.Svc.Repo.SecretaryEnabled(); !on {
		t.Fatal("not on")
	}
}

// Routes: GET and POST /assistant, POST /assistant/clear, nothing else.
func TestAssistantOnlyRoutes(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.on()
	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/assistant", 200},
		{http.MethodPut, "/assistant", 405},
		{http.MethodDelete, "/assistant", 405},
		{http.MethodGet, "/assistant/clear", 405},
		{http.MethodGet, "/assistant/other", 404},
		{http.MethodGet, "/assistant/clear/x", 404},
		{http.MethodPost, "/assistant/propose", 404},
	}
	for _, c := range cases {
		if rec := f.do(c.method, c.path, nil); rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
	for _, p := range []string{"/assistant", "/assistant/clear"} {
		rec := f.do(http.MethodPost, p, url.Values{"q": {"hi"}}, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") })
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-site POST %s = %d", p, rec.Code)
		}
	}
	if f.net.count() != 0 {
		t.Fatal("a refused request reached the provider")
	}
}

// c5: the provider is Anthropic with the fixed model whatever is saved, "not set
// up" without an Anthropic key, and the environment's Anthropic key wins even with
// an OpenAI key and an OpenAI Coach.
func TestSecretaryProviderResolution(t *testing.T) {
	newH := func(t *testing.T) *Handler {
		f := newSecFixture(t, secText("x"))
		f.h.SecretaryProvider = nil
		return f.h
	}
	t.Run("nothing set", func(t *testing.T) {
		if newH(t).secretaryProvider() != nil {
			t.Fatal("a provider with no key")
		}
	})
	t.Run("saved openai", func(t *testing.T) {
		h := newH(t)
		if err := h.Service.SaveAISettings(services.AISettingsInput{Provider: "openai", APIKey: "sk-test-FAKE-fictional-0123456789"}); err != nil {
			t.Fatal(err)
		}
		if h.secretaryProvider() != nil {
			t.Fatal("the Secretary used a saved OpenAI key")
		}
	})
	t.Run("saved anthropic with another model", func(t *testing.T) {
		h := newH(t)
		if err := h.Service.SaveAISettings(services.AISettingsInput{Provider: "anthropic", ChatModel: "claude-opus-5-5", APIKey: "sk-ant-test-FAKE-fictional-0123456789"}); err != nil {
			t.Fatal(err)
		}
		p, ok := h.secretaryProvider().(*healthcoach.Anthropic)
		if !ok || p.Model() != "claude-sonnet-5-5" || !p.SecretaryReady() {
			t.Fatalf("provider %v", h.secretaryProvider())
		}
	})
	t.Run("env with both keys", func(t *testing.T) {
		h := newH(t)
		h.AIEnvManaged = true
		h.AIEnvAnthropicKey = "sk-ant-test-FAKE-env-0123456789"
		h.Coach = healthcoach.NewOpenAI("sk-test-FAKE", "", spendmeter.Unwired)
		p, ok := h.secretaryProvider().(*healthcoach.Anthropic)
		if !ok || p.Model() != "claude-sonnet-5-5" {
			t.Fatalf("provider %v", h.secretaryProvider())
		}
		h.AIEnvAnthropicKey = ""
		if h.secretaryProvider() != nil {
			t.Fatal("env-managed with no Anthropic key must be not set up, saved key ignored")
		}
	})
}

func TestAssistantNotSetUpWithoutKey(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.on()
	f.h.SecretaryProvider = nil
	wantAll(t, f.page(), "isn't set up yet")
	if rec := f.ask("hello"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST without a key = %d", rec.Code)
	}
	if f.net.count() != 0 {
		t.Fatal("a call without a key")
	}
}

// The Secretary has its own sentences: none says Health Coach.
func TestAssistantOwnSentences(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	var pages []string
	pages = append(pages, f.page()) // off
	f.on()
	f.h.SecretaryProvider = nil
	pages = append(pages, f.page()) // not set up
	pages = append(pages, f.ask("q").Body.String())
	f2 := newSecFixture(t, secMsg("end_turn", `[]`))
	f2.on()
	pages = append(pages, f2.ask("q").Body.String()) // unavailable
	for i, p := range pages {
		if strings.Contains(p, "Health Coach") {
			t.Errorf("page %d says Health Coach", i)
		}
	}
}

// GYST-353: the page tells Jay the mail-built replies are removed after 48
// hours AND that copies can outlive that in server backups. "Kept 48 hours"
// alone overstated deletion; this pins the exact sentence so a reword fails.
func TestAssistantPageStatesMailReplyRetentionAndBackups(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.on()
	p := f.page()
	wantAll(t, p, "replies built from them are removed from the app after 48 hours and never sent again; copies can stay in server backups until those backups are deleted)")
	wantNone(t, p, "kept 48 hours")
}

// c4: the US$15 warning shows on the page past the line and not below it, and
// the spending card names Secretary rows.
func TestAssistantShowsSpendWarning(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.on()
	wantNone(t, f.page(), "past the US$15.00 warning")
	f.seedSettled("secretary", 16_000_000)
	wantAll(t, f.page(), "past the US$15.00 warning", `id="sec-spend-warning"`)
}

func (f *secFixture) seedSettled(agent string, micro int64) {
	f.t.Helper()
	at := clock.FormatInstant(f.env.Svc.Now())
	res, err := f.env.DB.Exec(`INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES (?, 'chat', 'anthropic', 'claude-sonnet-5-5', 'normal', 'reserved', ?, '2026-11-19', 1, ?, '2026-11')`, agent, micro, at)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := f.env.DB.Exec(`UPDATE ai_spend_ledger SET state='settled', settled_micro=?, settled_at=?, input_tokens=1, output_tokens=1, served_model='claude-sonnet-5-5' WHERE id=?`, micro, at, id); err != nil {
		f.t.Fatal(err)
	}
}

func TestSpendCardSaysSecretary(t *testing.T) {
	if spendKind("secretary") != "Secretary" || spendKind("coach") != "Coach" || spendKind("camera") != "Photo" {
		t.Fatal("spendKind labels")
	}
	f := newSecFixture(t, secText("x"))
	at := clock.FormatInstant(f.env.Svc.Now())
	res, err := f.env.DB.Exec(`INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('secretary', 'chat', 'anthropic', 'claude-sonnet-5-5', 'normal', 'reserved', 2500000, '2026-11-19', 1, ?, '2026-11')`, at)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := f.env.DB.Exec(`UPDATE ai_spend_ledger SET state='unclear', settled_at=? WHERE id=?`, at, id); err != nil {
		t.Fatal(err)
	}
	if page := getSettings(t, f.h, f.cookie); !strings.Contains(page, "· Secretary ·") {
		t.Fatal("the spending card does not name the Secretary row")
	}
}

// A question with a key in it is refused before anything is stored or sent, and
// the key is not put back in the page or the logs.
func TestAssistantGuardRefusalLeavesNoTrace(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.on()
	rec := f.ask("please remember " + secCard)
	if rec.Code != http.StatusBadRequest || !strings.Contains(html.UnescapeString(rec.Body.String()), secretary.ErrOwnWords.Error()) {
		t.Fatalf("code %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "4111") || strings.Contains(f.logs.String(), "4111") {
		t.Fatal("the typed number is in the page or the log")
	}
	if f.net.count() != 0 || f.count(`SELECT COUNT(*) FROM assistant_turns`) != 0 || f.count(`SELECT COUNT(*) FROM ai_spend_ledger`) != 0 {
		t.Fatal("something was stored or sent")
	}
}

// Finding 4: a question with a card number is never put back in the form, on any
// early failure.
func TestAssistantEarlyFailuresNeverEchoUncheckedQuestion(t *testing.T) {
	bad := "remember " + secCard
	tooLong := bad + " " + strings.Repeat("a", assistant.MaxQuestion)
	f := newSecFixture(t, secText("x"))
	// Off.
	if rec := f.ask(bad); rec.Code != http.StatusConflict || strings.Contains(rec.Body.String(), "4111") {
		t.Fatalf("off: code %d or the number echoed", rec.Code)
	}
	// Too long.
	f.on()
	if rec := f.ask(tooLong); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "4111") {
		t.Fatalf("too long: code %d or the number echoed", rec.Code)
	}
	// No key.
	f.h.SecretaryProvider = nil
	if rec := f.ask(bad); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "4111") {
		t.Fatalf("no key: code %d or the number echoed", rec.Code)
	}
	if f.net.count() != 0 {
		t.Fatal("something was sent")
	}
}

// "Some items were left out" shows only when items were and the turn was not stopped.
func TestAssistantLeftOutLine(t *testing.T) {
	f := newSecFixture(t, secTool("list_tasks"), secText("Two tasks."))
	f.on()
	f.env.SeedTasks()
	if err := f.env.Svc.Repo.CreateTask(&modelsTask{Title: "Pay with " + secCard, Category: "personal", Priority: "high", Status: "pending", DueDate: "2026-11-19", RepeatType: "none"}); err != nil {
		t.Fatal(err)
	}
	f.ask("what is due")
	page := f.page()
	wantAll(t, page, "Two tasks.", "Some items were left out")
	wantNone(t, page, "4111")
	// A reply that left nothing out has no such line.
	f2 := newSecFixture(t, secText("Nothing special."))
	f2.on()
	f2.ask("hello")
	wantNone(t, f2.page(), "Some items were left out")
}

func TestAssistantClearAndNav(t *testing.T) {
	f := newSecFixture(t, secText("An answer."))
	// GYST-298: listed while off too, so Jay can find the page that tells him how to turn it on.
	if len(secretaryPages(f.h)) != 1 {
		t.Fatal("the Secretary is not in the navigation while off")
	}
	f.on()
	if len(secretaryPages(f.h)) != 1 {
		t.Fatal("the Secretary is not in the navigation while on with a key")
	}
	f.ask("hello")
	wantAll(t, f.page(), "An answer.", "Clear chat")
	if rec := f.do(http.MethodPost, "/assistant/clear", url.Values{}); rec.Code != http.StatusSeeOther {
		t.Fatalf("clear = %d", rec.Code)
	}
	if f.count(`SELECT COUNT(*) FROM assistant_turns`) != 0 {
		t.Fatal("Clear left rows")
	}
	wantNone(t, f.page(), "An answer.")
	if strings.Contains(f.logs.String(), "hello") || strings.Contains(f.logs.String(), "An answer") {
		t.Fatal("chat text in the log")
	}
}

func secretaryPages(h *Handler) []pageDef {
	var out []pageDef
	for _, p := range h.pagesNow() {
		if p.ID == "secretary" {
			out = append(out, p)
		}
	}
	return out
}

var (
	_ = fmt.Sprint
	_ *sql.DB
)

type modelsTask = models.Task

// GYST-298: the main menu always has a Secretary link (sidebar), on a
// signed-in page whatever the switch says, so Jay can find the page and turn it on.
func TestSecretaryMenuLinkOnEverySignedInPage(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	for _, state := range []string{"off", "on"} {
		if state == "on" {
			f.on()
		}
		for _, path := range []string{"/today", "/settings", "/assistant"} {
			rec := f.do(http.MethodGet, path, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s = %d", state, path, rec.Code)
			}
			body := rec.Body.String()
			if n := strings.Count(body, `<a href="/assistant"`); n != 1 {
				t.Fatalf("%s %s: %d Secretary menu links, want 1 (sidebar)", state, path, n)
			}
		}
	}
}

// GYST-298: off says so and links to Settings > Secretary; on shows the normal page.
func TestAssistantOffStateLinksToSettings(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	wantAll(t, f.page(), "The Secretary is off", `href="/settings#secretary"`)
	f.on()
	on := f.page()
	wantNone(t, on, "The Secretary is off", "sec-state-off")
	wantAll(t, on, "Conversation")
}

// GYST-335: the Settings copy must not claim the Secretary only reads;
// it can propose items, and nothing is added or sent until Jay approves.
func TestSettingsSecretaryCopySaysProposalsNeedApproval(t *testing.T) {
	h := authHandler(t)
	page := getSettings(t, h, signIn(t, h))
	wantNone(t, page, "can't change anything", "It only reads")
	wantAll(t, page,
		"It can suggest a new task, project or email, but nothing is added or sent until you approve it on its card.",
		"Each question sends",
		"It is off until")
}

// GYST-313 (security): the refused-turn log carries the plain withheld sentence,
// never the source or the guard kind that the page's error text names.
func TestRefusalCategoryLogsPlainWithheldSentence(t *testing.T) {
	err := fmt.Errorf("turn: %w", &secretary.WithheldError{Source: "tool get_health_today", Kind: "api_token"})
	got := refusalCategory(err)
	if got != secretary.ErrWithheld.Error() {
		t.Fatalf("category %q, want the plain sentence", got)
	}
	for _, bad := range []string{"get_health_today", "api_token", "Withheld by"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q is in the logged category", bad)
		}
	}
	if refusalCategory(secretary.ErrOwnWords) != secretary.ErrOwnWords.Error() {
		t.Fatal("other refusals keep their sentence")
	}
}

// GYST-313: Jay's page names the tool and the kind of a withheld answer, also
// after a reload, while the log call carries the plain sentence only.
func TestAssistantPageNamesWithheldToolAndKindAfterReload(t *testing.T) {
	f := newSecFixture(t, secText("x"))
	f.on()
	qid, err := f.env.Svc.Repo.AddAssistantQuestion("how is my day", f.env.Svc.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env.Svc.Repo.AddAssistantReply(qid, secretary.ErrWithheld.Error(), "notice",
		[]string{"by:tool get_health_today", "kind:card_number"}, 0, false, f.env.Svc.Now()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // the second GET is the reload
		page := html.UnescapeString(f.page())
		wantAll(t, page, secretary.ErrWithheld.Error(), "Withheld by tool get_health_today: card_number.")
	}
}

func TestAssistantRefusedWithheldNamesRowOnPageButLogsPlainSentence(t *testing.T) {
	for _, w := range []*secretary.WithheldError{
		{Source: "rules", Kind: "licence_key"},
		{Source: "day brief", Kind: "card_number"},
		{Source: "tool get_health_today", Kind: "api_token"},
	} {
		f := newSecFixture(t, secText("x"))
		f.on()
		req := httptest.NewRequest(http.MethodPost, "/assistant", nil)
		req = req.WithContext(context.WithValue(req.Context(), requestIDKey{}, "0a1b2c3d4e5f6071"))
		rec := httptest.NewRecorder()
		f.h.assistantRefused(rec, req, "", fmt.Errorf("turn: %w", w))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: code %d", w.Source, rec.Code)
		}
		wantAll(t, html.UnescapeString(rec.Body.String()), "Withheld by "+w.Source+": "+w.Kind+".")
		logged := f.logs.String()
		if !strings.Contains(logged, "secretary refused") || !strings.Contains(logged, "key or licence number") {
			t.Fatalf("%s: no plain-sentence log line: %s", w.Source, logged)
		}
		for _, bad := range []string{w.Source, w.Kind, "Withheld by"} {
			if strings.Contains(logged, bad) {
				t.Errorf("%s: %q is in the log", w.Source, bad)
			}
		}
	}
}
