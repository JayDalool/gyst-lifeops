//go:build devscripted

package devscripted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
)

// GYST-339: the scripted transport. Fictional text only.

const goodURL = "https://api.anthropic.com/v1/messages"

func post(t *testing.T, tr http.RoundTripper, url, body string, ctx context.Context) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return tr.RoundTrip(req)
}

const starterBody = `{"model":"claude-test","messages":[{"role":"user","content":[{"type":"text","text":"What is due today?"}]}],"tools":[{"name":"list_tasks"}]}`

func TestStarterPromptCallsItsToolThenAnswersWithACount(t *testing.T) {
	tr := New()
	resp, err := post(t, tr, goodURL+"?beta=true", starterBody, context.Background())
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	var r reply
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	if r.StopReason != "tool_use" || r.Model != "claude-test" || r.Content[0].Name != "list_tasks" {
		t.Fatalf("first reply: %s", raw)
	}
	second := `{"model":"claude-test","messages":[{"role":"user","content":[{"type":"text","text":"What is due today?"}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"` + r.Content[0].ID + `","name":"list_tasks","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + r.Content[0].ID + `","content":[{"type":"text","text":"{\"tasks\":[{},{},{}]}"}]}]}],"tools":[{"name":"list_tasks"}]}`
	resp, err = post(t, tr, goodURL, second, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), Prefix) || !strings.Contains(string(raw), "3 items") {
		t.Fatalf("second reply: %s", raw)
	}
}

func TestAToolThatIsNotOfferedGetsTheHelpLine(t *testing.T) {
	body := strings.Replace(starterBody, `"list_tasks"}]`, `"list_projects"}]`, 1)
	resp, err := post(t, New(), goodURL, body, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "I only answer") || strings.Contains(string(raw), "tool_use") {
		t.Fatalf("reply: %s", raw)
	}
}

// c3: any other method, host, scheme, path or query is refused with no reply.
func TestOtherRequestShapesAreRefused(t *testing.T) {
	for _, url := range []string{
		"http://api.anthropic.com/v1/messages",
		"https://api.anthropic.com.example.org/v1/messages",
		"https://example.org/v1/messages",
		"https://api.anthropic.com/v1/complete",
		"https://api.anthropic.com/v1/messages/",
		"https://api.anthropic.com/v1/messages?beta=false",
		"https://api.anthropic.com/v1/messages?beta=true&x=1",
		"https://api.anthropic.com/v1/messages?",
		"https://user@api.anthropic.com/v1/messages",
		"https://api.anthropic.com:8443/v1/messages",
		"https://api.openai.com/v1/responses",
	} {
		if resp, err := post(t, New(), url, starterBody, context.Background()); err == nil || resp != nil {
			t.Errorf("%s was answered", url)
		}
	}
	get, _ := http.NewRequest(http.MethodGet, goodURL, nil)
	if resp, err := New().RoundTrip(get); err == nil || resp != nil {
		t.Error("GET was answered")
	}
	if _, err := post(t, New(), goodURL, "not json", context.Background()); !errors.Is(err, ErrRefused) {
		t.Errorf("bad JSON: %v", err)
	}
}

// c3: the transport answers without any connection step.
func TestRoundTripNeverDialsOrResolves(t *testing.T) {
	var fired atomic.Int64
	trace := &httptrace.ClientTrace{
		GetConn:      func(string) { fired.Add(1) },
		DNSStart:     func(httptrace.DNSStartInfo) { fired.Add(1) },
		ConnectStart: func(string, string) { fired.Add(1) },
	}
	ctx := httptrace.WithClientTrace(context.Background(), trace)
	if _, err := post(t, New(), goodURL, starterBody, ctx); err != nil {
		t.Fatal(err)
	}
	if fired.Load() != 0 {
		t.Fatal("a connection step fired")
	}
}

// c3: the transport and the refuse-all one write no log line, so a question
// or a tool result can never reach a log through them.
func TestNoLogLineIsWritten(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	_, _ = post(t, New(), goodURL, starterBody, context.Background())
	_, _ = post(t, New(), "https://example.org/", starterBody, context.Background())
	_, _ = post(t, RefuseAll(), goodURL, starterBody, context.Background())
	if buf.Len() != 0 {
		t.Fatalf("log output: %q", buf.String())
	}
}

func TestRefuseAllRefusesEverything(t *testing.T) {
	if resp, err := post(t, RefuseAll(), goodURL, starterBody, context.Background()); err == nil || resp != nil {
		t.Fatal("the refuse-all transport answered")
	}
}

func TestWithheldQuestionRepliesWithACardShapedNumber(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"scripted: withheld"}]}`
	resp, err := post(t, New(), goodURL, body, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "4111 1111 1111 1111") {
		t.Fatalf("reply: %s", raw)
	}
}
