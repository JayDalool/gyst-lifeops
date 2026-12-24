//go:build devscripted

package handlers

import (
	"context"
	"errors"
	"html"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"lifeops-tracker/internal/devscripted"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/spendmeter"
)

// GYST-339: the scripted Secretary through the real handler, adapter, meter,
// content check, taint rule and Confirm. Every value is fictional.

type countingTransport struct{ n atomic.Int64 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, errors.New("test: the default transport must not be used")
}

// newScriptedFixture is the Secretary fixture with the scripted meter and no
// provider credential anywhere. http.DefaultTransport is replaced for the whole
// test: the scripted path must never touch it (c3).
func newScriptedFixture(t *testing.T) (*secFixture, *countingTransport) {
	t.Helper()
	f := newSecFixture(t)
	meter := &spendmeter.Meter{Ledger: f.ledger, Next: devscripted.New()}
	f.h.Meter = meter
	f.h.UseDevScriptedSecretary(meter)
	f.on()
	counting := &countingTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = counting
	t.Cleanup(func() { http.DefaultTransport = old })
	return f, counting
}

func TestScriptedStarterPromptAnswersWithNoCredential(t *testing.T) {
	f, counting := newScriptedFixture(t)
	f.env.SeedTasks()
	if f.h.AIEnvAnthropicKey != "" || f.h.AIEnvManaged {
		t.Fatal("the fixture holds a provider credential")
	}
	if rec := f.ask("What is due today?"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d: %s", rec.Code, rec.Body.String())
	}
	page := f.page()
	wantAll(t, page, devscripted.Prefix, "Looked at: Tasks")
	if counting.n.Load() != 0 {
		t.Fatalf("http.DefaultTransport was used %d times", counting.n.Load())
	}
	// The real meter ran: one settled ledger row per scripted request.
	if f.count(`SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'settled'`) != 2 {
		t.Fatal("the scripted turn did not settle two ledger rows")
	}
}

func TestScriptedSuggestATaskShowsConfirmAndConfirmAddsIt(t *testing.T) {
	f, _ := newScriptedFixture(t)
	if rec := f.ask("scripted: suggest a task"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d: %s", rec.Code, rec.Body.String())
	}
	wantAll(t, f.page(), devscripted.Prefix, "Add this task?", "Scripted: water the plants", "Confirm")
	var id int64
	var hash string
	if err := f.env.DB.QueryRow(`SELECT id, payload_hash FROM approval_requests ORDER BY id DESC LIMIT 1`).Scan(&id, &hash); err != nil {
		t.Fatal(err)
	}
	if f.tasks() != 0 {
		t.Fatal("a task exists before Confirm")
	}
	if code := f.confirm(id, hash); code != http.StatusSeeOther || f.tasks() != 1 || f.status(id) != "applied" {
		t.Fatalf("confirm %d, tasks %d, status %s", code, f.tasks(), f.status(id))
	}
}

// 'scripted: withheld' makes the model "reply" with a card-shaped number: the
// real content check must stop it before it is stored or shown.
func TestScriptedWithheldIsStoppedByTheContentCheck(t *testing.T) {
	f, _ := newScriptedFixture(t)
	rec := f.ask("scripted: withheld")
	page := f.page()
	// The turn ends with the fixed withheld sentence, never the reply itself.
	if !strings.Contains(html.UnescapeString(page), secretary.ErrWithheld.Error()) {
		t.Fatalf("the withheld sentence is not on the page (POST %d)", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "4111") || strings.Contains(page, "4111") || strings.Contains(f.logs.String(), "4111") {
		t.Fatal("the withheld number reached the page or the logs")
	}
	if strings.Contains(page, devscripted.Prefix) {
		t.Fatal("the scripted reply text was shown")
	}
}

func scriptedMailFixture(t *testing.T) *secFixture {
	t.Helper()
	f, _ := newScriptedFixture(t)
	f.env.Svc.MailSender = noSender{}
	f.env.Svc.MailGate = func(context.Context) bool { return true }
	f.env.Svc.MailMACKeyPath = t.TempDir() + "/mac.key"
	f.env.Svc.MailProcessStart = f.env.Svc.Now().Add(-time.Hour)
	f.h.Approvals.ProcessStart = f.env.Svc.MailProcessStart
	acts := f.env.Svc.SecretaryActions()
	f.h.Approvals.Register(acts[len(acts)-1])
	return f
}

func TestScriptedDraftMailProposesToTheTypedAddress(t *testing.T) {
	f := scriptedMailFixture(t)
	if rec := f.ask("scripted: draft a mail to pat@example.com"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d: %s", rec.Code, rec.Body.String())
	}
	if f.count(`SELECT COUNT(*) FROM approval_requests WHERE kind = 'zoho.mail.send' AND status = 'pending'`) != 1 {
		t.Fatal("no pending mail proposal")
	}
}

// The taint rule: a turn that read outside text (get_day_brief always counts)
// cannot propose a mail. The refusal must come from the rule, not from the
// scripted help-line fallback.
func TestScriptedBriefThenMailIsRefusedByTheTaintRule(t *testing.T) {
	f := scriptedMailFixture(t)
	if rec := f.ask("scripted: brief then mail to pat@example.com"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d: %s", rec.Code, rec.Body.String())
	}
	page := html.UnescapeString(f.page())
	if strings.Contains(page, "I only answer") {
		t.Fatal("the help line answered, so the mail step never ran")
	}
	wantAll(t, page, devscripted.Prefix, "was refused by the app's own rules", "Looked at: Day brief")
	if f.count(`SELECT COUNT(*) FROM approval_requests`) != 0 {
		t.Fatal("a tainted turn stored a mail proposal")
	}
}

func TestScriptedUnknownQuestionGetsTheHelpLine(t *testing.T) {
	f, _ := newScriptedFixture(t)
	if rec := f.ask("tell me a story"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d", rec.Code)
	}
	wantAll(t, f.page(), devscripted.Prefix, "I only answer")
}
