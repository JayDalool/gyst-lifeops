package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"lifeops-tracker/internal/healthcoach"
)

// A spend-guard refusal on Coach shows its sentence, not the generic
// "couldn't answer" text (GYST-199).
func TestCoachSpendRefusalShowsSentence(t *testing.T) {
	fc := &fakeCoach{err: fmt.Errorf("send: %w", healthcoach.ErrSpendHardCap)}
	h := coachHandler(t, fc)
	w := ask(h, "Hi there", "")
	body := w.Body.String()
	if !strings.Contains(body, healthcoach.ErrSpendHardCap.Error()) {
		t.Fatalf("refusal sentence missing (status %d)", w.Code)
	}
	if strings.Contains(body, healthcoach.ErrUnavailable.Error()) {
		t.Fatal("refusal showed the generic provider failure text")
	}
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", w.Code)
	}
}

// Every spend-guard refusal on the camera gets its fixed sentence in the JSON
// error, with 429 (never 503, which the camera script replaces with "set up yet").
func TestPhotoSpendRefusalsShowSentences(t *testing.T) {
	for _, known := range healthcoach.SpendRefusals {
		h := visionHandler(t, &fakeVision{err: fmt.Errorf("send: %w", known)})
		w := doPhoto(h, photoReq(t, "photo", testJPEG(t), nil))
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] != known.Error() {
			t.Errorf("%v: body %s", known, w.Body.String())
		}
		if w.Code != http.StatusTooManyRequests {
			t.Errorf("%v: status %d, want 429", known, w.Code)
		}
	}
}
