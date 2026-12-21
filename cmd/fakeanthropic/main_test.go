//go:build browsercheck

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(t *testing.T, h http.Handler, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	b, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, string(b)
}

func servedModel(t *testing.T, raw string) string {
	t.Helper()
	var r struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("reply is not valid JSON: %v: %s", err, raw)
	}
	return r.Model
}

// GYST-305: the meter prices a reply by its served model, so the fake must
// echo the requested one; anything it cannot echo safely becomes "fake".
func TestFakeEchoesRequestedModel(t *testing.T) {
	h := newHandler("ok")
	cases := []struct{ name, model, want string }{
		{"sonnet", "claude-sonnet-5-5", "claude-sonnet-5-5"},
		{"opus", "claude-opus-5-5", "claude-opus-5-5"},
		{"empty", "", "fake"},
		{"64 bytes", strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{"65 bytes", strings.Repeat("a", 65), "fake"},
	}
	for _, c := range cases {
		body, _ := json.Marshal(map[string]any{"model": c.model, "messages": []any{}})
		code, out := post(t, h, string(body))
		if code != 200 || servedModel(t, out) != c.want {
			t.Errorf("%s: code %d model %q, want %q", c.name, code, servedModel(t, out), c.want)
		}
	}
	// No model field at all.
	if _, out := post(t, h, `{}`); servedModel(t, out) != "fake" {
		t.Errorf("missing model: %s", out)
	}
	// Quotes and backslashes in the model must not break the reply.
	weird := `a"b\c`
	body, _ := json.Marshal(map[string]any{"model": weird})
	if _, out := post(t, h, string(body)); servedModel(t, out) != weird {
		t.Errorf("quotes and backslashes: %s", out)
	}
}

func TestFakeModesUnchanged(t *testing.T) {
	if code, out := post(t, newHandler("credit"), `{"model":"m"}`); code != 402 || !strings.Contains(out, `"billing_error"`) {
		t.Errorf("credit: %d %s", code, out)
	}
	if code, out := post(t, newHandler("spend"), `{"model":"m"}`); code != 400 || !strings.Contains(out, "You have reached your specified API usage limits") {
		t.Errorf("spend: %d %s", code, out)
	}
	code, out := post(t, newHandler("ok"), `{"model":"m"}`)
	if code != 200 || !strings.Contains(out, "Fictional coach reply.") || strings.Contains(out, "Test lentil stew") {
		t.Errorf("ok without json_schema: %d %s", code, out)
	}
	code, out = post(t, newHandler("ok"), `{"model":"m","output_config":{"format":{"type":"json_schema"}}}`)
	if code != 200 || !strings.Contains(out, "Test lentil stew") {
		t.Errorf("ok with json_schema: %d %s", code, out)
	}
}
