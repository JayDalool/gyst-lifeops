package assistant_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
	"lifeops-tracker/internal/spendmeter"
)

func TestFixturesAreHitsForTheGuard(t *testing.T) {
	for _, f := range []string{cardNumber, fakeKey} {
		if !secretary.Guard(f) {
			t.Fatalf("fixture %q is not a guard hit", f)
		}
	}
}

// c1/c4: an answer comes from the tools with a "Looked at" line, and each request
// is one ledger row labelled secretary/chat/normal on the pinned model.
func TestAskSavesAnswerAndOneLedgerRowPerStep(t *testing.T) {
	r := newRig(t,
		msg("tool_use", `[`+toolUse("tu_1", "list_tasks")+`]`),
		text("You have tasks due today."))
	r.on()
	r.env.SeedTasks()
	res, err := r.ask("What is due today?")
	if err != nil || res.Notice || res.Text != "You have tasks due today." {
		t.Fatalf("res %+v err %v", res, err)
	}
	if r.net.count() != 2 || r.ledger() != 2 {
		t.Fatalf("requests %d ledger %d, want 2 and 2", r.net.count(), r.ledger())
	}
	if n := r.count(`SELECT COUNT(*) FROM ai_spend_ledger WHERE agent='secretary' AND task='chat' AND class='normal' AND model='claude-sonnet-5-5'`); n != 2 {
		t.Fatalf("secretary/chat/normal rows = %d, want 2", n)
	}
	view, err := r.svc.View()
	if err != nil || len(view) != 2 || view[1].Looked != "Looked at: Tasks" {
		t.Fatalf("view %+v err %v", view, err)
	}
	// c5: the model is fixed and there is no fallback model or beta.
	b := r.net.body(0)
	if b["model"] != "claude-sonnet-5-5" || b["fallbacks"] != nil {
		t.Fatalf("model %v fallbacks %v", b["model"], b["fallbacks"])
	}
}

func TestMissingSwitchRowIsOff(t *testing.T) {
	r := newRig(t, text("x"))
	_, err := r.ask("hello")
	r.nothingHappened(err, assistant.ErrOff)
	if on, _ := r.env.Svc.Repo.SecretaryEnabled(); on {
		t.Fatal("a fresh database must have the Secretary off")
	}
	if err := r.env.Svc.Repo.SetSecretaryEnabled(true, r.env.Svc.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.env.Svc.Repo.SetSecretaryEnabled(false, r.env.Svc.Now()); err != nil {
		t.Fatal(err)
	}
	_, err = r.ask("hello")
	r.nothingHappened(err, assistant.ErrOff)
}

func TestNotSetUpWithoutProvider(t *testing.T) {
	r := newRig(t, text("x"))
	r.on()
	_, err := r.svc.Ask(context.Background(), assistant.Input{Question: "hi", Catalogue: r.catalogue()})
	r.nothingHappened(err, assistant.ErrNotSetUp)
}

// A provider missing any protection, a nil catalogue or a nil store each store and
// send nothing.
func TestMissingPieceStoresAndSendsNothing(t *testing.T) {
	meterFor := func(r *rig) *spendmeter.Meter { return &spendmeter.Meter{Ledger: r.led, Next: r.net} }
	build := map[string]func(r *rig) assistant.Provider{
		"no label": func(r *rig) assistant.Provider {
			return healthcoach.NewAnthropic("test-only-key-fictional", "", meterFor(r)).WithoutFallback().WithContentCheck(assistant.ContentCheck).WithSendBoundary(assistant.SendBoundary)
		},
		"no fallback switch": func(r *rig) assistant.Provider {
			return healthcoach.NewAnthropic("test-only-key-fictional", "", meterFor(r)).WithSpendLabel(healthcoach.SecretaryLabel).WithContentCheck(assistant.ContentCheck).WithSendBoundary(assistant.SendBoundary)
		},
		"no content check": func(r *rig) assistant.Provider {
			return healthcoach.NewAnthropic("test-only-key-fictional", "", meterFor(r)).WithSpendLabel(healthcoach.SecretaryLabel).WithoutFallback().WithSendBoundary(assistant.SendBoundary)
		},
		"no send boundary": func(r *rig) assistant.Provider {
			return healthcoach.NewAnthropic("test-only-key-fictional", "", meterFor(r)).WithSpendLabel(healthcoach.SecretaryLabel).WithoutFallback().WithContentCheck(assistant.ContentCheck)
		},
	}
	for name, mk := range build {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, text("x"))
			r.on()
			r.prov = mk(r)
			_, err := r.ask("hello")
			r.nothingHappened(err, assistant.ErrFailClosed)
		})
	}
	t.Run("nil catalogue", func(t *testing.T) {
		r := newRig(t, text("x"))
		r.on()
		_, err := r.svc.Ask(context.Background(), assistant.Input{Question: "hi", Provider: r.prov})
		r.nothingHappened(err, assistant.ErrFailClosed)
	})
	t.Run("nil store", func(t *testing.T) {
		r := newRig(t, text("x"))
		r.on()
		_, err := assistant.New(nil, r.env.Svc.Now).Ask(context.Background(), assistant.Input{Question: "hi", Provider: r.prov, Catalogue: r.catalogue()})
		r.nothingHappened(err, assistant.ErrFailClosed)
	})
	t.Run("no turn in the context", func(t *testing.T) {
		// A provider used outside a turn is stopped at its send boundary before
		// the meter reserves anything.
		r := newRig(t, text("x"))
		_, err := r.prov.Respond(context.Background(), healthcoach.Request{System: "s", History: []healthcoach.Message{{Role: "user", Text: "q"}}})
		if err == nil || r.net.count() != 0 || r.ledger() != 0 {
			t.Fatalf("err %v requests %d ledger %d", err, r.net.count(), r.ledger())
		}
	})
}

// c3 history: the last 8 stored messages, whole pairs, a hit pair dropped, never
// backfilled, then the question last.
func TestRequestIsPastThenQuestion(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	for i := 1; i <= 6; i++ {
		a := fmt.Sprintf("answer %d", i)
		if i == 5 {
			a = "your key is " + fakeKey
		}
		r.seedPair(fmt.Sprintf("question %d", i), a)
	}
	if _, err := r.ask("final question"); err != nil {
		t.Fatal(err)
	}
	roles, texts := r.net.messages(0)
	want := []string{"question 3", "answer 3", "question 4", "answer 4", "question 6", "answer 6", "final question"}
	if fmt.Sprint(texts) != fmt.Sprint(want) {
		t.Fatalf("messages %q, want %q", texts, want)
	}
	for i, role := range roles {
		if (i%2 == 0) != (role == "user") {
			t.Fatalf("roles do not alternate: %v", roles)
		}
	}
	raw := r.net.rawAll()
	for _, never := range []string{"question 1", "question 2", "question 5", fakeKey} {
		if strings.Contains(raw, never) {
			t.Fatalf("request holds %q", never)
		}
	}
}

// A window that starts on a reply drops it, and an unanswered question is dropped,
// counts in the 8, and shows a fixed line.
func TestUnansweredQuestionNotResent(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	repo := r.env.Svc.Repo
	for i := 1; i <= 3; i++ {
		r.seedPair(fmt.Sprintf("question %d", i), fmt.Sprintf("answer %d", i))
	}
	if _, err := repo.AddAssistantQuestion("crashed question", r.env.Svc.Now()); err != nil {
		t.Fatal(err)
	}
	r.seedPair("question 4", "answer 4")
	// 9 rows now; the last 8 start on question 1's reply, which is dropped.
	if _, err := r.ask("final"); err != nil {
		t.Fatal(err)
	}
	_, texts := r.net.messages(0)
	want := []string{"question 2", "answer 2", "question 3", "answer 3", "question 4", "answer 4", "final"}
	if fmt.Sprint(texts) != fmt.Sprint(want) {
		t.Fatalf("messages %q, want %q", texts, want)
	}
	view, _ := r.svc.View()
	found := false
	for _, v := range view {
		if v.Text == assistant.NoAnswerText {
			found = true
		}
	}
	if !found {
		t.Fatal("the page does not say the question has no saved answer")
	}
}

// c3: a key typed in the question stops it before any row, request or ledger row.
func TestGuardBlocksQuestion(t *testing.T) {
	for _, q := range []string{cardNumber, "my key " + fakeKey, "4111​1111​1111​1111", "４１１１ １１１１ １１１１ １１１１"} {
		r := newRig(t, text("x"))
		r.on()
		_, err := r.ask(q)
		r.nothingHappened(err, secretary.ErrOwnWords)
	}
}

// c3: a stored pair or a task title that hits is never sent.
func TestGuardBlocksDayBriefAndHistory(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	r.env.SeedTasks()
	if err := r.env.Svc.Repo.CreateTask(taskTitled("Pay with " + cardNumber)); err != nil {
		t.Fatal(err)
	}
	r.seedPair("old question", "an old answer with "+cardNumber)
	if _, err := r.ask("what is due"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.net.rawAll(), "4111") || strings.Contains(r.net.rawAll(), "old question") {
		t.Fatal("a hit reached the request")
	}
}

// A hit in a tool result stops the turn: exactly the requests sent so far, the
// question and the fixed sentence stored, no later request.
func TestToolHitStopsTurn(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "get_health_today")+`]`), text("never sent"))
	r.on()
	r.hlth = leakyHealth{}
	res, err := r.ask("how is my day")
	// GYST-313: the notice is the plain sentence; the source and kind stay out of
	// it because it is sent back to the AI as history.
	if err != nil || !res.Notice || res.Text != secretary.ErrWithheld.Error() {
		t.Fatalf("res %+v err %v", res, err)
	}
	if r.net.count() != 1 || r.ledger() != 1 || r.turns() != 2 {
		t.Fatalf("requests %d ledger %d turns %d, want 1 1 2", r.net.count(), r.ledger(), r.turns())
	}
	if strings.Contains(r.net.rawAll(), "4111") {
		t.Fatal("the hit reached a request")
	}
}

// GYST-313 (security): the saved withheld notice is history on the next call, so
// neither it nor the AI's later request may carry the source or the guard kind.
func TestWithheldNoticeKeepsSourceAndKindFromLaterAICalls(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "get_health_today")+`]`), text("ok"))
	r.on()
	r.hlth = leakyHealth{}
	if _, err := r.ask("how is my day"); err != nil {
		t.Fatal(err)
	}
	var saved string
	if err := r.env.DB.QueryRow(`SELECT text FROM assistant_turns WHERE role = 'assistant' ORDER BY id DESC LIMIT 1`).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved != secretary.ErrWithheld.Error() {
		t.Fatalf("saved notice %q, want the plain sentence", saved)
	}
	r.hlth = secretarytest.FakeHealth{}
	if _, err := r.ask("and now"); err != nil {
		t.Fatal(err)
	}
	if r.net.count() != 2 {
		t.Fatalf("requests %d, want 2", r.net.count())
	}
	_, texts := r.net.messages(1)
	if !strings.Contains(strings.Join(texts, "\n"), secretary.ErrWithheld.Error()) {
		t.Fatalf("the later call did not carry the plain sentence: %q", texts)
	}
	for _, bad := range []string{"Withheld by", "tool get_health_today", "card"} {
		if strings.Contains(saved, bad) || strings.Contains(strings.Join(texts, "\n"), bad) {
			t.Errorf("%q reached the saved notice or the later AI call", bad)
		}
	}
}

// The model ends its turn with text and a tool_use whose result hits: Respond
// returns the text with no error, and only the fixed sentence is saved.
func TestToolHitOnFinalReply(t *testing.T) {
	r := newRig(t, msg("end_turn", `[{"type":"text","text":"Everything looks fine."},`+toolUse("tu_1", "get_health_today")+`]`))
	r.on()
	r.hlth = leakyHealth{}
	res, err := r.ask("how is my day")
	// GYST-313: the notice is the plain sentence; the source and kind stay out of
	// it because it is sent back to the AI as history.
	if err != nil || !res.Notice || res.Text != secretary.ErrWithheld.Error() {
		t.Fatalf("res %+v err %v", res, err)
	}
	if n := r.count(`SELECT COUNT(*) FROM assistant_turns WHERE text LIKE '%Everything looks fine%'`); n != 0 {
		t.Fatal("the model's text was saved")
	}
}

// A tool that fails in a way the guard does not know stops the turn with its own
// fixed sentence, and the row text never reaches the model.
func TestToolFailureStopsTurn(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "get_health_today")+`]`), text("never sent"))
	r.on()
	r.hlth = panicHealth{}
	res, err := r.ask("how is my day")
	if err != nil || !res.Notice || res.Text != secretary.ErrToolFailed.Error() {
		t.Fatalf("res %+v err %v", res, err)
	}
	if r.net.count() != 1 || strings.Contains(r.net.rawAll(), "private words") {
		t.Fatalf("requests %d; the error text must not be sent", r.net.count())
	}
}

// The model's own reply is checked: a key in its text, or half a card number in
// each of two text blocks (joined it hits), is never saved or shown.
func TestModelContentChecked(t *testing.T) {
	cases := map[string]string{
		"key in text":         text("Here is the key " + fakeKey),
		"joined blocks":       msg("end_turn", `[{"type":"text","text":"Card 4111 1111"},{"type":"text","text":"1111 1111 done"}]`),
		"key in a tool input": msg("tool_use", `[{"type":"tool_use","id":"tu_1","name":"list_tasks","input":{"note":"`+fakeKey+`"}}]`),
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, reply, text("never sent"))
			r.on()
			res, err := r.ask("anything")
			if err != nil || !res.Notice || res.Text != secretary.ErrWithheld.Error() {
				t.Fatalf("res %+v err %v", res, err)
			}
			if r.net.count() != 1 {
				t.Fatalf("requests %d, want 1", r.net.count())
			}
			if n := r.count(`SELECT COUNT(*) FROM assistant_turns WHERE text LIKE '%4111%' OR text LIKE '%sk-ant%'`); n != 0 {
				t.Fatal("a hit was saved")
			}
		})
	}
}

// A stored row that hits (written some other way) shows a fixed line and is not resent.
func TestStoredHitHiddenOnDisplayAndNotResent(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	r.seedPair("a question", "a reply with "+fakeKey)
	view, _ := r.svc.View()
	if len(view) != 2 || view[1].Text != assistant.HiddenText || strings.Contains(view[1].Text, "sk-ant") {
		t.Fatalf("view %+v", view)
	}
	if _, err := r.ask("next"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.net.rawAll(), "sk-ant") {
		t.Fatal("the stored hit was resent")
	}
}

// c4: a refused spend sends nothing, writes no ledger row and keeps no question.
func TestSpendRefusedWritesNothing(t *testing.T) {
	r := newRig(t, text("x"))
	r.on()
	at := "2026-11-19T10:00:00.000000000Z"
	if _, err := r.env.DB.Exec(`INSERT INTO ai_spend_ledger
		(agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('seed', 'seed', 'anthropic', 'claude-sonnet-5', 'normal', 'reserved', ?, '2026-11-19', 1, ?, '2026-11')`,
		spendmeter.HardCapMicro, at); err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.DB.Exec(`UPDATE ai_spend_ledger SET state = 'settled', settled_micro = ?, settled_at = ?, input_tokens = 1, output_tokens = 1, served_model = 'claude-sonnet-5'`, spendmeter.HardCapMicro, at); err != nil {
		t.Fatal(err)
	}
	_, err := r.ask("hello")
	if !errors.Is(err, healthcoach.ErrSpendHardCap) || !assistant.IsSpendRefusal(err) {
		t.Fatalf("err = %v", err)
	}
	if r.net.count() != 0 || r.ledger() != 1 || r.turns() != 0 {
		t.Fatalf("requests %d ledger %d turns %d, want 0 1 0", r.net.count(), r.ledger(), r.turns())
	}
}

// One question at a time, and the 31st in an hour is refused.
func TestSingleFlightAndHourlyCap(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	release := make(chan struct{})
	started := make(chan struct{})
	r.net.hold = func(n int, _ context.Context) {
		if n == 1 {
			close(started)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.svc.Ask(context.Background(), assistant.Input{Question: "one", Provider: r.prov, Catalogue: r.catalogue()})
		done <- err
	}()
	<-started
	r.env.SetNow(r.env.Svc.Now().Add(10 * time.Second))
	_, err := r.svc.Ask(context.Background(), assistant.Input{Question: "two", Provider: r.prov, Catalogue: r.catalogue()})
	if !errors.Is(err, assistant.ErrInFlight) {
		t.Fatalf("second concurrent question: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 30; i++ {
		r.env.SetNow(r.env.Svc.Now().Add(5 * time.Second))
		if _, err := r.svc.Ask(context.Background(), assistant.Input{Question: "q", Provider: r.prov, Catalogue: r.catalogue()}); err != nil {
			t.Fatalf("question %d: %v", i+1, err)
		}
	}
	r.env.SetNow(r.env.Svc.Now().Add(5 * time.Second))
	_, err = r.svc.Ask(context.Background(), assistant.Input{Question: "q", Provider: r.prov, Catalogue: r.catalogue()})
	if !errors.Is(err, assistant.ErrBusy) {
		t.Fatalf("31st question in an hour: %v", err)
	}
}

// Clear and off cancel a running turn, wait for it to stop, then write: no
// further request and no further ledger row after they return.
func TestClearAndOffWinTheBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(r *rig, now time.Time) error
		want func(t *testing.T, r *rig)
	}{
		{"clear", func(r *rig, _ time.Time) error { return r.svc.Clear() }, func(t *testing.T, r *rig) {
			if r.turns() != 0 {
				t.Fatalf("turns %d after Clear", r.turns())
			}
		}},
		{"off", func(r *rig, now time.Time) error {
			return r.svc.Stop(func() error { return r.env.Svc.Repo.SetSecretaryEnabled(false, now) })
		}, func(t *testing.T, r *rig) {
			if n := r.count(`SELECT COUNT(*) FROM assistant_turns WHERE text = ?`, assistant.StoppedText); n != 1 {
				t.Fatalf("off sentence rows = %d", n)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hevy := secretarytest.SlowHevy(true)
			r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "get_training_summary")+`]`), text("never sent"))
			r.env.ConnectHevy(hevy)
			r.env.SeedHevy(r.env.Svc.Now().Add(-3 * time.Hour))
			r.on()
			// Read the pinned clock before the goroutine: its ask moves the clock on.
			now := r.env.Svc.Now()
			done := make(chan error, 1)
			go func() { _, err := r.ask("how is training"); done <- err }()
			for i := 0; hevy.Fetches() == 0 && i < 500; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			if hevy.Fetches() == 0 {
				t.Fatal("the tool never started")
			}
			if err := tc.stop(r, now); err != nil {
				t.Fatal(err)
			}
			rows, reqs := r.ledger(), r.net.count()
			<-done
			hevy.Release()
			// Exactly one request and one ledger row at the stop, none added after.
			if r.net.count() != reqs || r.ledger() != rows || reqs != 1 || rows != 1 {
				t.Fatalf("after stop: requests %d (was %d) ledger %d (was %d), want exactly 1 request", r.net.count(), reqs, r.ledger(), rows)
			}
			tc.want(t, r)
		})
	}
}

// A request that is on the wire when Clear runs: the late reply is not saved, and
// no second request goes, even when another service instance did the Clear.
func TestLateReplyAfterClearNotSaved(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "list_tasks")+`]`), text("late answer"))
	r.on()
	release := make(chan struct{})
	started := make(chan struct{})
	r.net.hold = func(n int, _ context.Context) {
		if n == 1 {
			close(started)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() { _, err := r.ask("first"); done <- err }()
	<-started
	other := assistant.New(r.env.Svc.Repo, func() time.Time { return r.env.Svc.Now() }) // another instance does the Clear
	if err := other.Clear(); err != nil {
		t.Fatal(err)
	}
	// The new question exists before the old reply is released, so a late reply
	// that attached to it by mistake would be saved and seen below.
	freshID, err := r.env.Svc.Repo.AddAssistantQuestion("fresh", r.env.Svc.Now())
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if r.net.count() != 1 || r.turns() != 1 {
		t.Fatalf("requests %d turns %d, want 1 and 1 (only the fresh question)", r.net.count(), r.turns())
	}
	r.net.mu.Lock()
	r.net.hold = nil
	r.net.mu.Unlock()
	if n := r.count(`SELECT COUNT(*) FROM assistant_turns WHERE role = 'assistant' AND question_id = ?`, freshID); n != 0 {
		t.Fatal("the late reply was attached to the question made after Clear")
	}
	if _, err := r.ask("second"); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM assistant_turns WHERE text = 'late answer' AND question_id = 1`); n != 0 {
		t.Fatal("the late reply was attached to a new question")
	}
}

// clearingStore runs a hook once, right after the first history read: Clear
// finishing between that read and the turn's registration (GYST-256 review).
type clearingStore struct {
	*repository.Repository
	once sync.Once
	hook func()
}

func (c *clearingStore) ListAssistantTurns(n int) ([]repository.AssistantTurn, error) {
	rows, err := c.Repository.ListAssistantTurns(n)
	c.once.Do(c.hook)
	return rows, err
}

// Finding 1: a Clear that ends after the history was read and before the turn
// registered must not let the deleted history be sent.
func TestClearBetweenHistoryReadAndRegistrationSendsNothing(t *testing.T) {
	r := newRig(t, text("never sent"))
	r.on()
	r.seedPair("old fictional question", "old fictional answer")
	store := &clearingStore{Repository: r.env.Svc.Repo}
	store.hook = func() {
		if err := r.svc.Clear(); err != nil {
			t.Error(err)
		}
	}
	svc := assistant.New(store, func() time.Time { return r.env.Svc.Now() })
	if _, err := svc.Ask(context.Background(), assistant.Input{Question: "a new question", Provider: r.prov, Catalogue: r.catalogue()}); err != nil {
		t.Fatalf("err = %v, want a quiet stop", err)
	}
	if r.net.count() != 0 || r.ledger() != 0 {
		t.Fatalf("requests %d, ledger rows %d; want 0 and 0", r.net.count(), r.ledger())
	}
	if strings.Contains(r.net.rawAll(), "old fictional") || r.turns() != 0 {
		t.Fatalf("deleted history was sent or a row is left (turns %d)", r.turns())
	}
}

// Finding 1, empty history: Clear on the same service ends after the first read
// and before registration. Both reads are then empty, so only the service's own
// stop count can tell that a Clear happened in between.
func TestClearWithEmptyHistoryMidPreparationSendsNothing(t *testing.T) {
	r := newRig(t, text("never sent"))
	r.on()
	store := &clearingStore{Repository: r.env.Svc.Repo}
	svc := assistant.New(store, func() time.Time { return r.env.Svc.Now() })
	store.hook = func() {
		if err := svc.Clear(); err != nil {
			t.Error(err)
		}
	}
	if _, err := svc.Ask(context.Background(), assistant.Input{Question: "a fictional question", Provider: r.prov, Catalogue: r.catalogue()}); err != nil {
		t.Fatalf("err = %v, want a quiet stop", err)
	}
	if r.net.count() != 0 || r.ledger() != 0 || r.turns() != 0 {
		t.Fatalf("requests %d, ledger rows %d, chat rows %d; want 0, 0 and 0", r.net.count(), r.ledger(), r.turns())
	}
}

// delayedClearStore pauses Clear between its delete and its stop-count raise,
// which Stop does under the Secretary lock, and reports when a question insert
// lands in that gap. Cycle 3 of the GYST-256 review.
type delayedClearStore struct {
	*repository.Repository
	once     sync.Once
	hook     func()
	deleted  chan struct{}
	inserted chan struct{}
}

func (c *delayedClearStore) ListAssistantTurns(n int) ([]repository.AssistantTurn, error) {
	rows, err := c.Repository.ListAssistantTurns(n)
	c.once.Do(c.hook)
	return rows, err
}

func (c *delayedClearStore) ClearAssistantTurns() error {
	err := c.Repository.ClearAssistantTurns()
	close(c.deleted)
	// Without the lock the insert lands here and signals; with it the insert
	// waits for this Clear, so the wait ends by timeout. Then a short pause lets
	// an unlocked turn pass its own checks before the count is raised.
	select {
	case <-c.inserted:
	case <-time.After(300 * time.Millisecond):
	}
	time.Sleep(50 * time.Millisecond)
	return err
}

func (c *delayedClearStore) AddAssistantQuestion(q string, at time.Time) (int64, error) {
	id, err := c.Repository.AddAssistantQuestion(q, at)
	select {
	case <-c.inserted:
	default:
		close(c.inserted)
	}
	return id, err
}

// Clear deletes, a preparation inserts its question in between, and the Clear
// then raises the stop count: no question or notice may be stored, nothing sent.
func TestClearDeleteThenInsertThenCountStoresNothing(t *testing.T) {
	r := newRig(t, text("never sent"))
	r.on()
	store := &delayedClearStore{Repository: r.env.Svc.Repo, deleted: make(chan struct{}), inserted: make(chan struct{})}
	svc := assistant.New(store, func() time.Time { return r.env.Svc.Now() })
	cleared := make(chan error, 1)
	store.hook = func() { // after the history read: start Clear and let it delete first
		go func() { cleared <- svc.Clear() }()
		<-store.deleted
	}
	if _, err := svc.Ask(context.Background(), assistant.Input{Question: "a fictional question", Provider: r.prov, Catalogue: r.catalogue()}); err != nil {
		t.Fatalf("err = %v, want a quiet stop", err)
	}
	if err := <-cleared; err != nil {
		t.Fatal(err)
	}
	if r.net.count() != 0 || r.ledger() != 0 || r.turns() != 0 {
		t.Fatalf("requests %d, ledger rows %d, chat rows %d; want 0, 0 and 0", r.net.count(), r.ledger(), r.turns())
	}
}

func TestQuestionIDNotReusedAfterClear(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	repo := r.env.Svc.Repo
	a, _ := repo.AddAssistantQuestion("one", r.env.Svc.Now())
	if err := r.svc.Clear(); err != nil {
		t.Fatal(err)
	}
	b, _ := repo.AddAssistantQuestion("two", r.env.Svc.Now())
	if b <= a {
		t.Fatalf("id %d reused after Clear (was %d)", b, a)
	}
	if err := repo.AddAssistantReply(a, "stale", "answer", nil, 0, false, r.env.Svc.Now()); err == nil {
		t.Fatal("a reply for a cleared question was saved")
	}
}

func taskTitled(title string) *modelsTask { return newTask(title) }

var _ = sync.Mutex{}

// GYST-313: the page keeps the tool name and the guard kind of a withheld tool
// result, from a display-only mark stored beside the plain notice, and a reload
// (a fresh Service on the same store) still shows it.
func TestWithheldToolNoticeShowsNameAndKindAfterReload(t *testing.T) {
	r := newRig(t, msg("tool_use", `[`+toolUse("tu_1", "get_health_today")+`]`), text("never sent"))
	r.on()
	r.hlth = leakyHealth{}
	if _, err := r.ask("how is my day"); err != nil {
		t.Fatal(err)
	}
	const want = "Withheld by tool get_health_today: card_number."
	view, err := r.svc.View()
	if err != nil || len(view) != 2 || !view[1].Notice || view[1].Detail != want {
		t.Fatalf("view %+v err %v, want detail %q", view, err, want)
	}
	if view[1].Text != secretary.ErrWithheld.Error() {
		t.Fatalf("notice text %q is not the plain sentence", view[1].Text)
	}
	reloaded := assistant.New(r.env.Svc.Repo, func() time.Time { return r.env.Svc.Now() })
	view, err = reloaded.View()
	if err != nil || len(view) != 2 || view[1].Detail != want {
		t.Fatalf("after reload %+v err %v, want detail %q", view, err, want)
	}
}

// A stored mark that is not a plain name (edited row, comma, capitals) is never
// shown; the notice still reads as the plain sentence.
func TestWithheldMarkOnlyShowsPlainNames(t *testing.T) {
	r := newRig(t, text("x"))
	r.on()
	repo := r.env.Svc.Repo
	qid, err := repo.AddAssistantQuestion("q", r.env.Svc.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.AddAssistantReply(qid, secretary.ErrWithheld.Error(), "notice", []string{"by:Tool, X", "kind:card_number"}, 0, false, r.env.Svc.Now()); err != nil {
		t.Fatal(err)
	}
	view, err := r.svc.View()
	if err != nil || len(view) != 2 || view[1].Detail != "" {
		t.Fatalf("view %+v err %v, want no detail", view, err)
	}
}
