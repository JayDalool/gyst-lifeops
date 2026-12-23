package assistant_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/models"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
	"lifeops-tracker/internal/spendmeter"
)

// Fictional values only (AGENTS.md): a public card test number and a made-up key.
const (
	cardNumber = "4111 1111 1111 1111"
	fakeKey    = "sk-ant-api03-Zk3JqW9xV2mTb7NcR4yHd8LpF6sGa1Ue5oXi0QwE"
)

// fakeNet stands in for the provider behind the real Meter: it answers each send
// from a queue (the last answer repeats), records the bodies and can hold one.
type fakeNet struct {
	mu      sync.Mutex
	replies []string
	bodies  [][]byte
	// hold, when set, runs before reply n (1-based) is returned; it may block.
	hold func(n int, ctx context.Context)
}

func (f *fakeNet) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, _ := io.ReadAll(req.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, raw)
	n := len(f.bodies)
	reply := f.replies[min(n-1, len(f.replies)-1)]
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		hold(n, req.Context())
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
}

func (f *fakeNet) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *fakeNet) body(i int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var m map[string]any
	_ = json.Unmarshal(f.bodies[i], &m)
	return m
}

func (f *fakeNet) rawAll() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, x := range f.bodies {
		b.Write(x)
	}
	return b.String()
}

func msg(stop, content string) string {
	return `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"` + stop + `","content":` + content + `,"usage":{"input_tokens":1,"output_tokens":1}}`
}

func text(s string) string {
	b, _ := json.Marshal(s)
	return msg("end_turn", `[{"type":"text","text":`+string(b)+`}]`)
}

func toolUse(id, name string) string {
	return `{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{}}`
}

// leakyHealth answers Today with an object (not a list item) that holds a card
// number, which the gate cannot leave out: it stops the turn.
type leakyHealth struct{ secretarytest.FakeHealth }

func (leakyHealth) Today() (any, error) { return map[string]any{"note": cardNumber}, nil }

type rig struct {
	t    *testing.T
	env  *secretarytest.Env
	net  *fakeNet
	svc  *assistant.Service
	prov assistant.Provider
	led  *spendmeter.Ledger
	hlth secretary.HealthReader
	hevy *secretarytest.FakeHevy
}

func newRig(t *testing.T, replies ...string) *rig {
	t.Helper()
	env := secretarytest.New(t)
	n := &fakeNet{replies: replies}
	led := spendmeter.NewLedger(env.DB, env.Svc.Clock)
	meter := &spendmeter.Meter{Ledger: led, Next: n}
	r := &rig{t: t, env: env, net: n, led: led, hlth: secretarytest.FakeHealth{}}
	r.prov = r.provider(meter)
	r.svc = assistant.New(env.Svc.Repo, func() time.Time { return env.Svc.Now() })
	return r
}

func (r *rig) provider(meter http.RoundTripper) *healthcoach.Anthropic {
	return healthcoach.NewAnthropic("test-only-key-fictional", healthcoach.DefaultAnthropicModel, meter).
		WithSpendLabel(healthcoach.SecretaryLabel).WithoutFallback().
		WithContentCheck(assistant.ContentCheck).WithSendBoundary(assistant.SendBoundary)
}

func (r *rig) on() {
	r.t.Helper()
	if err := r.env.Svc.Repo.SetSecretaryEnabled(true, r.env.Svc.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) catalogue() *secretary.Catalogue {
	r.t.Helper()
	cat, err := secretary.New(secretary.Deps{Service: r.env.Svc, Health: r.hlth, Budget: time.Second})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(cat.Wait)
	return cat
}

// ask runs one question and moves the pinned clock on so the rate gap never
// refuses the next one.
func (r *rig) ask(q string) (assistant.Result, error) {
	r.t.Helper()
	res, err := r.svc.Ask(context.Background(), assistant.Input{Question: q, Provider: r.prov, Catalogue: r.catalogue()})
	r.env.SetNow(r.env.Svc.Now().Add(10 * time.Second))
	return res, err
}

func (r *rig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.env.DB.QueryRow(query, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) turns() int  { return r.count(`SELECT COUNT(*) FROM assistant_turns`) }
func (r *rig) ledger() int { return r.count(`SELECT COUNT(*) FROM ai_spend_ledger`) }

// nothingHappened is the fail-closed outcome: no request, no ledger row, no turn.
func (r *rig) nothingHappened(err error, want error) {
	r.t.Helper()
	if !errors.Is(err, want) {
		r.t.Fatalf("err = %v, want %v", err, want)
	}
	if r.net.count() != 0 || r.ledger() != 0 || r.turns() != 0 {
		r.t.Fatalf("requests %d, ledger rows %d, turns %d; want all 0", r.net.count(), r.ledger(), r.turns())
	}
}

func (r *rig) seedPair(q, a string) { r.seedPairTainted(q, a, false) }

// seedPairTainted stores a pair whose reply carries the given taint flag.
func (r *rig) seedPairTainted(q, a string, tainted bool) {
	r.t.Helper()
	repo := r.env.Svc.Repo
	id, err := repo.AddAssistantQuestion(q, r.env.Svc.Now())
	if err != nil {
		r.t.Fatal(err)
	}
	if err := repo.AddAssistantReply(id, a, "answer", nil, 0, tainted, r.env.Svc.Now()); err != nil {
		r.t.Fatal(err)
	}
}

// messages returns the roles and texts of request i.
func (f *fakeNet) messages(i int) (roles, texts []string) {
	body := f.body(i)
	for _, m := range body["messages"].([]any) {
		mm := m.(map[string]any)
		roles = append(roles, mm["role"].(string))
		if blocks, ok := mm["content"].([]any); ok && len(blocks) > 0 {
			if b, ok := blocks[0].(map[string]any); ok {
				s, _ := b["text"].(string)
				texts = append(texts, s)
				continue
			}
		}
		texts = append(texts, "")
	}
	return
}

type modelsTask = models.Task

func newTask(title string) *models.Task {
	return &models.Task{Title: title, Category: "personal", Priority: "high", Status: "pending", DueDate: "2026-11-19", RepeatType: "none"}
}

// panicHealth makes Today panic: a tool failure the guard does not know to be safe.
type panicHealth struct{ secretarytest.FakeHealth }

func (panicHealth) Today() (any, error) { panic("row 12 of the diary: private words") }
