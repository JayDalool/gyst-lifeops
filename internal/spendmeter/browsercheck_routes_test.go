//go:build browsercheck

package spendmeter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// These tests run only with -tags browsercheck. CI never sets the tag, so
// each seat runs them by hand on the exact head (GYST-305).

func TestBrowsercheckRouteParser(t *testing.T) {
	if _, err := LoopbackRoutes("http://127.0.0.1:8099/"); err != nil {
		t.Fatalf("loopback refused: %v", err)
	}
	for _, ok := range []string{"http://127.0.0.1:1/", "http://127.0.0.1:65535/"} {
		if _, err := LoopbackRoutes(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "https://127.0.0.1:8099/", "http://localhost:8099/", "http://[::1]:8099/",
		"http://127.0.0.2:8099/", "http://0.0.0.0:8099/", "http://10.0.0.1:8099/", "http://user@127.0.0.1:8099/",
		"http://127.0.0.1:8099@evil.example/", "http://127.0.0.1:8099/x", "http://127.0.0.1:8099/?x=1",
		"http://127.0.0.1:8099/#f", "http://127.0.0.1:8099", "http://127.0.0.1/", "http://127.0.0.1:0/",
		"http://127.0.0.1:00000/", "http://127.0.0.1:65536/", "http://127.0.0.1:99999/", "http://127.0.0.1.example.com:8099/"} {
		if _, err := LoopbackRoutes(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestBrowsercheckRoutesExactlyLoopback(t *testing.T) {
	got, err := LoopbackRoutes("http://127.0.0.1:8099/")
	if err != nil {
		t.Fatal(err)
	}
	want := []Route{
		{Provider: "anthropic", Scheme: "http", Host: "127.0.0.1:8099", Path: "/v1/messages"},
		{Provider: "anthropic", Scheme: "http", Host: "127.0.0.1:8099", Path: "/v1/messages", Query: "beta=true"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("routes = %#v, want exactly two loopback routes", got)
	}
	for _, r := range got {
		if strings.Contains(r.Host, "api.anthropic.com") || strings.Contains(r.Host, "api.openai.com") || r.Provider == "openai" {
			t.Errorf("real provider route present: %#v", r)
		}
	}
}

// An empty non-nil slice would make match() refuse every send; nil keeps the
// three real routes. The meter built as app.go builds it must then match them.
func TestBrowsercheckUnsetReturnsNilAndKeepsRealRoutes(t *testing.T) {
	if got, err := loadRoutes("", false); err != nil || got != nil {
		t.Fatalf("loadRoutes unset = %#v, %v; want nil, nil", got, err)
	}
	runChild(t, "TestBrowsercheckUnsetReturnsNilAndKeepsRealRoutes", []string{browsercheckEnv}, func(t *testing.T) {
		if got := BrowsercheckRoutes(); got != nil {
			t.Fatalf("BrowsercheckRoutes with the variable unset = %#v, want nil", got)
		}
		_, l, _ := newFixture(t)
		sent := 0
		m := &Meter{Ledger: l, Routes: BrowsercheckRoutes(), Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			sent++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"model":"claude-sonnet-5-5","usage":{"input_tokens":5,"output_tokens":2}}`))}, nil
		})}
		for _, u := range []string{"https://api.anthropic.com/v1/messages", "https://api.anthropic.com/v1/messages?beta=true"} {
			req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat"}),
				http.MethodPost, u, bytes.NewReader(smallBody("claude-sonnet-5-5", 100)))
			if _, err := m.RoundTrip(req); err != nil {
				t.Fatalf("%s: %v", u, err)
			}
		}
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "coach", Task: "chat"}),
			http.MethodPost, "http://127.0.0.1:8099/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5-5", 100)))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) || sent != 2 {
			t.Fatalf("loopback with no variable: err = %v sent = %d, want refusal and 2 real sends", err, sent)
		}
	})
}

func TestBrowsercheckMeterRefusesOtherHosts(t *testing.T) {
	routes, err := LoopbackRoutes("http://127.0.0.1:8099/")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"http://localhost:8099/v1/messages", "http://127.0.0.2:8099/v1/messages", "http://[::1]:8099/v1/messages",
		"https://api.anthropic.com/v1/messages", "https://api.openai.com/v1/responses", "http://127.0.0.1:8100/v1/messages",
		"https://127.0.0.1:8099/v1/messages"} {
		database, l, _ := newFixture(t)
		sent := 0
		m := &Meter{Ledger: l, Routes: routes, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
			sent++
			return nil, errors.New("must not be sent")
		})}
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "camera", Task: "meal_photo"}),
			http.MethodPost, u, bytes.NewReader(smallBody("claude-sonnet-5-5", 100)))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) || sent != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
			t.Errorf("%s: err = %v sent = %d rows = %d, want a refusal with nothing sent", u, err, sent, countRows(t, database, "ai_spend_ledger"))
		}
	}
}

// An echo fake on loopback, like cmd/fakeanthropic. It counts requests.
func echoFake(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var req struct {
			Model string `json:"model"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"msg_fake","type":"message","role":"assistant","model":%q,"stop_reason":"end_turn","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":1,"output_tokens":1}}`, req.Model)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestBrowsercheckLoopbackSendSettles(t *testing.T) {
	srv, hits := echoFake(t)
	routes, err := LoopbackRoutes(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	database, l, _ := newFixture(t)
	m := &Meter{Ledger: l, Routes: routes}
	for i := 0; i < 4; i++ { // one more than the three-unclear pause
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "camera", Task: "meal_photo"}),
			http.MethodPost, srv.URL+"/v1/messages", bytes.NewReader(smallBody("claude-sonnet-5-5", 100)))
		resp, err := m.RoundTrip(req)
		if err != nil {
			t.Fatalf("send %d: %v (AI must not pause)", i, err)
		}
		resp.Body.Close()
	}
	var settled, other int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'settled' AND agent = 'camera'`).Scan(&settled)
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state != 'settled'`).Scan(&other)
	if settled != 4 || other != 0 || hits.Load() != 4 {
		t.Fatalf("settled %d, other %d, fake hits %d; want 4, 0, 4", settled, other, hits.Load())
	}
}

func TestBrowsercheckGuardStillRefuses(t *testing.T) {
	srv, hits := echoFake(t)
	routes, err := LoopbackRoutes(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		body   string
		header http.Header
	}{
		{"unpriced model", string(smallBody("claude-unpriced-9", 100)), http.Header{}},
		{"extra body field", `{"model":"claude-sonnet-5-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":[]}`, http.Header{}},
		{"disallowed anthropic- header", string(smallBody("claude-sonnet-5-5", 100)), http.Header{"Anthropic-Dangerous-Opt-In": {"true"}}},
	}
	for _, c := range cases {
		database, l, _ := newFixture(t)
		m := &Meter{Ledger: l, Routes: routes}
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), Label{Agent: "camera", Task: "meal_photo"}),
			http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(c.body))
		req.Header = c.header
		if _, err := m.RoundTrip(req); err == nil {
			t.Errorf("%s: sent, want a refusal", c.name)
		}
		if n := countRows(t, database, "ai_spend_ledger"); n != 0 {
			t.Errorf("%s: %d ledger rows, want 0", c.name, n)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("the fake got %d requests, want none", hits.Load())
	}
}

// A rejected value stops the program at start-up: the test binary is its own
// subprocess and its init panics before any test runs. The panic text names
// only the variable and the shape, never the rejected value.
func TestBrowsercheckBadEnvStopsStartup(t *testing.T) {
	for _, bad := range []string{"https://api.anthropic.com/", "http://127.0.0.1:0/", "http://127.0.0.1:65536/"} {
		out, err := selfRun("TestBrowsercheckBadEnvStopsStartup", browsercheckEnv+"="+bad)
		if err == nil || !strings.Contains(out, browsercheckEnv+" must be http://127.0.0.1:<port>/ with a port from 1 to 65535") {
			t.Errorf("%q: err = %v out = %s", bad, err, out)
		}
		if strings.Contains(out, "api.anthropic.com") || strings.Contains(out, "65536") {
			t.Errorf("%q: the rejected value was echoed: %s", bad, out)
		}
	}
	if os.Getenv(childEnv) == "1" {
		t.Fatal("start-up did not stop")
	}
}

// The one fixed start-up line names only the loopback host:port.
func TestBrowsercheckStartupLine(t *testing.T) {
	if os.Getenv(childEnv) == "1" {
		return
	}
	out, err := selfRun("TestBrowsercheckStartupLine", browsercheckEnv+"=http://127.0.0.1:8099/")
	if err != nil {
		t.Fatalf("subprocess failed: %v %s", err, out)
	}
	lines := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "browsercheck build:") {
			lines++
			if !strings.HasSuffix(l, "browsercheck build: spend meter routes limited to 127.0.0.1:8099") {
				t.Errorf("start-up line = %q", l)
			}
		}
	}
	if lines != 1 {
		t.Fatalf("%d start-up lines, want exactly one: %s", lines, out)
	}
}

const childEnv = "GYST_TEST_CHILD"

// selfRun re-runs this test binary on one test with extra environment.
func selfRun(test string, env ...string) (string, error) {
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$")
	cmd.Env = append(os.Environ(), append([]string{childEnv + "=1"}, env...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// runChild runs body in a subprocess with the named variables removed, so a
// test of the "unset" case does not depend on the caller's environment.
func runChild(t *testing.T, test string, unset []string, body func(*testing.T)) {
	t.Helper()
	if os.Getenv(childEnv) == "1" {
		body(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$")
	for _, kv := range os.Environ() {
		drop := false
		for _, u := range unset {
			if strings.HasPrefix(kv, u+"=") {
				drop = true
			}
		}
		if !drop {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, childEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("subprocess: %v\n%s", err, out)
	}
}
