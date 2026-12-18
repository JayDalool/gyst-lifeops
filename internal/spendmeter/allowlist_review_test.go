package spendmeter

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Zero-send tests for GYST-199 review (code p8 #4): every refusal below must
// leave nothing sent and no ledger row.
func TestPerSiteBodiesDuplicatesAndFractionsSendNothing(t *testing.T) {
	database, l, _ := newFixture(t)
	sent := 0
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return nil, errors.New("must not be sent")
	})}
	ctx := WithLabel(context.Background(), Label{Agent: "coach", Task: "chat"})
	const (
		chat  = "https://api.anthropic.com/v1/messages?beta=true"
		photo = "https://api.anthropic.com/v1/messages"
		resp  = "https://api.openai.com/v1/responses"
	)
	msg := `"messages":[{"role":"user","content":"hi"}]`
	img := `{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"AAAA"}}`
	cases := []struct{ name, url, body string }{
		{"duplicate top-level key", photo, `{"model":"claude-sonnet-5-5","max_tokens":10,"max_tokens":4000,` + msg + `}`},
		{"duplicate nested key", photo, `{"model":"claude-sonnet-5-5","max_tokens":10,"messages":[{"role":"user","role":"user","content":"hi"}]}`},
		{"duplicate key in a tool input", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"n","input":{"k":1,"k":2}}]}]}`},
		{"fractional max_tokens", photo, `{"model":"claude-sonnet-5-5","max_tokens":100.5,` + msg + `}`},
		{"fractional max_output_tokens", resp, `{"model":"gpt-6.1-sol","max_output_tokens":10.5,"store":false,"input":[{"role":"user","content":"hi"}]}`},
		{"empty fallbacks list", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"fallbacks":[],` + msg + `}`},
		{"empty fallback object", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"fallbacks":[{}],` + msg + `}`},
		{"two fallbacks", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"fallbacks":[{"model":"claude-sonnet-5"},{"model":"claude-sonnet-5"}],` + msg + `}`},
		{"fallback text value", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"fallbacks":"default",` + msg + `}`},
		{"structured output on the chat route", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"output_config":{"format":{"type":"json_schema","schema":{}}},` + msg + `}`},
		{"image on the chat route", chat, `{"model":"claude-sonnet-5-5","max_tokens":10,"messages":[{"role":"user","content":[` + img + `]}]}`},
		{"tools on the photo route", photo, `{"model":"claude-sonnet-5-5","max_tokens":10,"tools":[{"type":"custom","name":"n","description":"d","input_schema":{"type":"object"}}],` + msg + `}`},
		{"tool call on the photo route", photo, `{"model":"claude-sonnet-5-5","max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_use","id":"a","name":"n","input":{}}]}]}`},
		{"assistant turn on the photo route", photo, `{"model":"claude-sonnet-5-5","max_tokens":10,"messages":[{"role":"assistant","content":"hi"}]}`},
		{"photo without messages", photo, `{"model":"claude-sonnet-5-5","max_tokens":10}`},
		{"openai chat with structured output", resp, `{"model":"gpt-6.1-sol","max_output_tokens":10,"store":false,"input":[{"role":"user","content":"hi"}],"text":{"format":{"type":"json_schema","schema":{}}},"tools":[{"type":"function","name":"n","description":"d","parameters":{}}]}`},
		{"openai chat with an image", resp, `{"model":"gpt-6.1-sol","max_output_tokens":10,"store":false,"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/jpeg;base64,AAAA"}]}]}`},
		{"openai photo with two inputs", resp, `{"model":"gpt-6.1-sol","max_output_tokens":10,"store":false,"input":[{"role":"user","content":[]},{"role":"user","content":[]}],"text":{"format":{"type":"json_schema","schema":{}}}}`},
	}
	for _, c := range cases {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader([]byte(c.body)))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) {
			t.Errorf("%s: err = %v, want ErrNotRecognised", c.name, err)
		}
	}
	if sent != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
		t.Fatalf("%d sends, %d rows after refusals, want 0 and 0", sent, countRows(t, database, "ai_spend_ledger"))
	}
}

func TestLabelPairsRouteHostAndHeadersAreFixed(t *testing.T) {
	database, l, _ := newFixture(t)
	sent := 0
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return nil, errors.New("not sent")
	})}
	body := smallBody("claude-sonnet-5", 10)
	good := WithLabel(context.Background(), Label{Agent: "coach", Task: "chat"})
	do := func(ctx context.Context, rawURL string, mutate func(*http.Request)) error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
		if mutate != nil {
			mutate(req)
		}
		_, err := m.RoundTrip(req)
		return err
	}
	// A pair that is not on the fixed list has no class, so it has no label.
	for _, l := range []Label{{"coach", "other"}, {"other", "chat"}, {"", ""}, {"coach", ""}} {
		if err := do(WithLabel(context.Background(), l), "https://api.anthropic.com/v1/messages", nil); !errors.Is(err, ErrNoLabel) {
			t.Errorf("label %+v: err = %v, want ErrNoLabel", l, err)
		}
	}
	// The class comes from the list; no listed pair is urgent today.
	for pair, class := range knownPairs {
		if class == ClassUrgent {
			t.Errorf("%+v is urgent: none may be until a reviewed change adds one", pair)
		}
	}
	// The encoded path is what goes on the wire; its decoded form is not the route.
	encoded := func(r *http.Request) {
		r.URL = &url.URL{Scheme: "https", Host: "api.anthropic.com", Path: "/v1/messages", RawPath: "/v1/%6Dessages"}
	}
	if err := do(good, "https://api.anthropic.com/v1/messages", encoded); !errors.Is(err, ErrNotRecognised) {
		t.Errorf("encoded path: err = %v, want ErrNotRecognised", err)
	}
	if err := do(good, "https://api.anthropic.com/v1/messages", func(r *http.Request) { r.Host = "api.example.invalid" }); !errors.Is(err, ErrNotRecognised) {
		t.Errorf("Host header for another server: err = %v, want ErrNotRecognised", err)
	}
	// The same beta field under two casings is two copies, not one.
	twoBeta := func(r *http.Request) {
		r.Header["anthropic-beta"] = []string{fallbackBeta}
		r.Header["Anthropic-Beta"] = []string{fallbackBeta}
	}
	fb := `{"model":"claude-sonnet-5-5","max_tokens":10,"fallbacks":[{"model":"claude-sonnet-5"}],"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(good, http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", strings.NewReader(fb))
	twoBeta(req)
	if _, err := m.RoundTrip(req); !errors.Is(err, ErrNotRecognised) {
		t.Errorf("beta field under two casings: err = %v, want ErrNotRecognised", err)
	}
	if sent != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
		t.Fatalf("%d sends and %d rows from refused requests", sent, countRows(t, database, "ai_spend_ledger"))
	}
}

// GYST-199 review r2 p8 #4: a model belongs to one provider. A Claude id on
// OpenAI and an OpenAI id on Anthropic send nothing and leave no row.
func TestModelIsBoundToItsProviderBeforeReserve(t *testing.T) {
	database, l, _ := newFixture(t)
	sent := 0
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return nil, errors.New("must not be sent")
	})}
	ctx := WithLabel(context.Background(), Label{Agent: "coach", Task: "chat"})
	cases := []struct{ name, url, body string }{
		{"claude id on openai", "https://api.openai.com/v1/responses",
			`{"model":"claude-sonnet-5-5","max_output_tokens":10,"store":false,"input":[{"role":"user","content":"hi"}]}`},
		{"openai id on anthropic chat", "https://api.anthropic.com/v1/messages?beta=true",
			`{"model":"gpt-6.1-sol","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
		{"openai id on anthropic photo", "https://api.anthropic.com/v1/messages",
			`{"model":"gpt-6.1-sol","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
	}
	for _, c := range cases {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.url, strings.NewReader(c.body))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNoPrice) {
			t.Errorf("%s: err = %v, want ErrNoPrice", c.name, err)
		}
	}
	if sent != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
		t.Fatalf("%d sends, %d rows, want 0 and 0", sent, countRows(t, database, "ai_spend_ledger"))
	}
}

// GYST-256: the label list is exactly Coach chat, camera meal photos and the
// Secretary's chat, all normal class. Any other Secretary pair, and a pair with a
// Secretary half missing, is refused with nothing sent and no ledger row.
func TestKnownPairsIncludeSecretaryChatOnly(t *testing.T) {
	want := map[Label]Class{
		{Agent: "coach", Task: "chat"}:        ClassNormal,
		{Agent: "camera", Task: "meal_photo"}: ClassNormal,
		{Agent: "secretary", Task: "chat"}:    ClassNormal,
	}
	if len(knownPairs) != len(want) {
		t.Fatalf("knownPairs has %d entries, want %d", len(knownPairs), len(want))
	}
	for l, c := range want {
		if knownPairs[l] != c {
			t.Errorf("%+v: class %q, want %q", l, knownPairs[l], c)
		}
	}
	database, l, _ := newFixture(t)
	sent := 0
	m := &Meter{Ledger: l, Next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		sent++
		return nil, errors.New("not sent")
	})}
	body := smallBody("claude-sonnet-5-5", 10)
	for _, lb := range []Label{{"secretary", "other"}, {"secretary", ""}, {"other", "chat"}, {"", "chat"}} {
		req, _ := http.NewRequestWithContext(WithLabel(context.Background(), lb), http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
		if _, err := m.RoundTrip(req); !errors.Is(err, ErrNoLabel) {
			t.Errorf("label %+v: err = %v, want ErrNoLabel", lb, err)
		}
	}
	if sent != 0 || countRows(t, database, "ai_spend_ledger") != 0 {
		t.Fatalf("%d sends and %d rows after refusals, want 0 and 0", sent, countRows(t, database, "ai_spend_ledger"))
	}
}
