//go:build browsercheck

package healthcoach

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"lifeops-tracker/internal/spendmeter"
)

// GYST-305: the real adapter, pointed at a loopback fake the way the
// browser-check hook points it, passes the real meter on the loopback routes:
// the camera's plain /v1/messages and the Coach's ?beta=true, and settles.
func TestBrowsercheckAdapterThroughMeterSettles(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		paths = append(paths, r.URL.RequestURI())
		mu.Unlock()
		text := "ok"
		if strings.Contains(string(raw), "json_schema") {
			text = goodVision
		}
		textJSON, _ := json.Marshal(text)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"msg_fake","type":"message","role":"assistant","model":%q,"stop_reason":"end_turn","content":[{"type":"text","text":%s}],"usage":{"input_tokens":1,"output_tokens":1}}`, req.Model, textJSON)
	}))
	defer srv.Close()

	base := srv.URL + "/"
	if u, err := browsercheckBaseURL(base); err != nil || u != base {
		t.Fatalf("the adapter's own check refused the fake: %v", err)
	}
	old := anthropicBaseURL
	anthropicBaseURL = base
	defer func() { anthropicBaseURL = old }()

	routes, err := spendmeter.LoopbackRoutes(base)
	if err != nil {
		t.Fatal(err)
	}
	m, database := wiredMeter(t, &recordingProvider{})
	m.Next, m.Routes = nil, routes // the real transport to the loopback fake

	a := NewAnthropic("test-only-key", "", m)
	if res, err := a.Respond(context.Background(), coachRequest()); err != nil || res.Text != "ok" {
		t.Fatalf("coach: %q %v", res.Text, err)
	}
	for i := 0; i < 3; i++ { // three photos in a row must not pause AI
		if _, err := a.AnalyzeFoodPhoto(context.Background(), fakeJPEG); err != nil {
			t.Fatalf("photo %d: %v", i, err)
		}
	}
	mu.Lock()
	got := fmt.Sprint(paths)
	mu.Unlock()
	if got != "[/v1/messages?beta=true /v1/messages /v1/messages /v1/messages]" {
		t.Fatalf("requests seen by the fake: %s", got)
	}
	var settled, other int
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'settled'`).Scan(&settled)
	database.QueryRow(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state != 'settled'`).Scan(&other)
	if settled != 4 || other != 0 {
		t.Fatalf("settled %d, other %d; want 4, 0", settled, other)
	}
}
