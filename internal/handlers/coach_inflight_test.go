package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/healthcoach"
)

// blockingCoach holds the first request open until released, so a second one
// arrives while it is still being answered (GYST-246).
type blockingCoach struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingCoach) Name() string { return "blocking" }

func (b *blockingCoach) Respond(ctx context.Context, _ healthcoach.Request) (healthcoach.Response, error) {
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return healthcoach.Response{Text: "Fictional reply."}, nil
}

const (
	coachInFlightText = "Your last question is still being answered"
	coachBusyText     = "The Health Coach is busy. Try again in a moment"
)

// A second question while one is running says so, not "busy". Fails if the
// limiter's in-flight refusal is reported as ErrBusy.
func TestCoachSecondQuestionWhileAnsweringSaysStillBeingAnswered(t *testing.T) {
	bc := &blockingCoach{started: make(chan struct{}), release: make(chan struct{})}
	h := testHandler(t)
	h.Coach = bc
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- ask(h, "First question", "") }()
	select {
	case <-bc.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request never reached the provider")
	}
	w := ask(h, "First question", "")
	body := w.Body.String()
	if w.Code != http.StatusTooManyRequests || !strings.Contains(body, coachInFlightText) {
		t.Fatalf("second request: %d, want 429 with %q", w.Code, coachInFlightText)
	}
	if strings.Contains(body, "is busy") {
		t.Fatal("in-flight request showed the busy message")
	}
	close(bc.release)
	if r := <-first; r.Code != http.StatusSeeOther {
		t.Fatalf("first request: %d", r.Code)
	}
	if msgs, _ := h.Service.Repo.ListCoachMessages(40); len(msgs) != 2 {
		t.Fatalf("stored %d messages, want one question and one answer", len(msgs))
	}
}

// A provider 429/529 keeps today's busy message and never the in-flight one,
// and Send works again afterwards. Fails if every busy becomes "still being
// answered".
func TestCoachProviderBusyKeepsBusyMessage(t *testing.T) {
	fc := &fakeCoach{err: healthcoach.ErrBusy}
	h := coachHandler(t, fc)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, h.Service.Location())
	h.Service.Clock.Now = func() time.Time { return now }
	w := ask(h, "Hi there", "")
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), coachBusyText) || strings.Contains(w.Body.String(), coachInFlightText) {
		t.Fatalf("provider busy: %d", w.Code)
	}
	now = now.Add(10 * time.Second)
	fc.err, fc.reply = nil, "OK"
	if w := ask(h, "Hi there", ""); w.Code != http.StatusSeeOther {
		t.Fatalf("send after provider busy: %d", w.Code)
	}
}

// The 3 s gap keeps the busy message once the first request has finished.
func TestCoachGapKeepsBusyMessage(t *testing.T) {
	h := coachHandler(t, &fakeCoach{reply: "OK"})
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, h.Service.Location())
	h.Service.Clock.Now = func() time.Time { return now }
	if w := ask(h, "First", ""); w.Code != http.StatusSeeOther {
		t.Fatalf("first: %d", w.Code)
	}
	w := ask(h, "Too soon", "")
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), coachBusyText) || strings.Contains(w.Body.String(), coachInFlightText) {
		t.Fatalf("gap: %d", w.Code)
	}
}

// The hourly cap keeps the busy message too.
func TestCoachHourlyCapKeepsBusyMessage(t *testing.T) {
	var l coachLimiter
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		if err := l.acquireWhy(now); err != nil {
			t.Fatalf("request %d refused: %v", i, err)
		}
		l.release()
		now = now.Add(4 * time.Second)
	}
	if err := l.acquireWhy(now); err != healthcoach.ErrBusy {
		t.Fatalf("41st request in an hour: %v, want ErrBusy", err)
	}
}

// The guard is a static file: no inline script on the page, and the page
// loads it and marks the forms and the Send button it acts on.
func TestCoachPageLoadsStaticGuard(t *testing.T) {
	h := coachHandler(t, &fakeCoach{reply: "OK"})
	page := cfgGet(t, h, "/health/coach")
	for _, want := range []string{`<script defer src="/static/js/coach-guard.js?v=guard-1"></script>`, `data-coach-form`, `data-coach-send`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(page, "<script>") {
		t.Error("inline script on the Coach page")
	}
	js, err := os.ReadFile("../../web/static/js/coach-guard.js")
	if err != nil || !strings.Contains(string(js), "Thinking") {
		t.Fatalf("coach-guard.js missing or lacks the Thinking label: %v", err)
	}
}
