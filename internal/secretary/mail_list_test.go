package secretary_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// GYST-323: list_mail. Every sender and subject is made up.

type fakeLister struct {
	rows  []secretary.MailHeader
	at    time.Time
	ok    *bool
	err   error
	calls int
	last  struct {
		limit  int
		unread bool
	}
}

func (f *fakeLister) Headers(_ context.Context, limit int, unreadOnly bool) ([]secretary.MailHeader, time.Time, bool, error) {
	f.calls++
	f.last.limit, f.last.unread = limit, unreadOnly
	ok := true
	if f.ok != nil {
		ok = *f.ok
	}
	return f.rows, f.at, ok, f.err
}

func listCatalogue(t *testing.T, e *secretarytest.Env, l secretary.MailLister, on func() bool, p secretary.Proposer) *secretary.Catalogue {
	t.Helper()
	cat, err := secretary.New(secretary.Deps{Service: e.Svc, Health: secretarytest.FakeHealth{}, Budget: time.Second, MailList: l, MailOn: on, Proposer: p})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Wait)
	return cat
}

func TestMailQuestion(t *testing.T) {
	for q, want := range map[string]bool{
		"Do I have new mail?": true, "any email today": true, "Check my e-mail": true, "what is in my inbox": true,
		"how many unread": true, "who is the sender of the last one": true, "Emails from Pat?": true, "mailbox status": true,
		"What is due today?": false, "When is the next prayer?": false, "Show my calendar": false, "mailman schedule": false,
		"How has my training been": false, "": false,
	} {
		if got := secretary.MailQuestion(q); got != want {
			t.Errorf("MailQuestion(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestListMailOnlyWithAListerAndEqualsTheAllowlist(t *testing.T) {
	e := secretarytest.New(t)
	if names := strings.Join(listCatalogue(t, e, nil, nil, nil).Names(), ","); strings.Contains(names, "list_mail") {
		t.Fatalf("offered without a lister: %s", names)
	}
	cat := listCatalogue(t, e, &fakeLister{}, func() bool { return true }, nil)
	want := []string{
		"get_health_today", "get_health_plan", "get_weight_trend", "get_training_summary", "get_recent_workouts",
		"get_exercise_progress", "get_hevy_routines", "get_food_products", "get_daily_checklist",
		"get_day_brief", "list_tasks", "list_projects", "get_prayer_times", "get_courses",
		"get_connected_accounts", "list_mail",
	}
	if got := strings.Join(cat.Names(), ","); got != strings.Join(want, ",") {
		t.Fatalf("registry %s", got)
	}
}

// Standing authorization: no confirm step; rows come back as untrusted envelopes
// with local-minute times; the limit defaults to 10 and is clamped to 20.
func TestListMailReturnsUntrustedEnvelopes(t *testing.T) {
	e := secretarytest.New(t)
	at := e.Svc.Now().Add(-2 * time.Minute)
	l := &fakeLister{rows: []secretary.MailHeader{
		{Sender: "Pat <pat@example.com>", Subject: "Synthetic invoice 42\u202e hidden", Received: at, Unread: true},
		{Sender: "lee@example.com", Subject: "Synthetic lunch", Received: at.Add(-time.Hour)},
	}, at: at}
	cat := listCatalogue(t, e, l, func() bool { return true }, nil)
	out, err := secretarytest.Run(t, cat, "list_mail", `{"unread_only":true,"limit":99}`)
	if err != nil {
		t.Fatal(err)
	}
	if l.last.limit != 20 || !l.last.unread {
		t.Errorf("lister got %+v", l.last)
	}
	var got struct {
		Available bool `json:"available"`
		Stale     bool `json:"stale"`
		Messages  []struct {
			Sender, Subject secretary.Envelope
			Received        string
			Unread          bool
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Available || got.Stale || len(got.Messages) != 2 {
		t.Fatalf("%s", out)
	}
	m := got.Messages[0]
	if !m.Sender.Untrusted || m.Sender.Source != "email" || !m.Subject.Untrusted || !strings.HasPrefix(m.Subject.Text, "Synthetic invoice 42") {
		t.Errorf("envelopes %+v", m)
	}
	if strings.ContainsRune(m.Subject.Text, '\u202e') {
		t.Error("a hidden character survived")
	}
	if len(m.Received) != len("2006-01-02T15:04") || !m.Unread {
		t.Errorf("row %+v", m)
	}
	// Default limit.
	if _, err := secretarytest.Run(t, cat, "list_mail", `{}`); err != nil || l.last.limit != 10 || l.last.unread {
		t.Errorf("default %+v %v", l.last, err)
	}
}

// KEY TEST at the tool: a switch turned Off during the turn reads nothing, and a
// store that says "nothing available" is not an empty mailbox.
func TestListMailChecksTheSwitchBeforeAnyRead(t *testing.T) {
	e := secretarytest.New(t)
	l := &fakeLister{rows: []secretary.MailHeader{{Sender: "pat@example.com", Subject: "Synthetic invoice 42", Received: e.Svc.Now()}}, at: e.Svc.Now()}
	on := true
	cat := listCatalogue(t, e, l, func() bool { return on }, nil)
	on = false
	out, err := secretarytest.Run(t, cat, "list_mail", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if l.calls != 0 {
		t.Errorf("the lister was read %d times with the switch Off", l.calls)
	}
	if strings.Contains(out, "pat@example.com") || !strings.Contains(out, `"available":false`) {
		t.Errorf("answer %s", out)
	}
	// No switch func at all reads Off too.
	cat2 := listCatalogue(t, e, l, nil, nil)
	if out, _ := secretarytest.Run(t, cat2, "list_mail", `{}`); l.calls != 0 || !strings.Contains(out, `"available":false`) {
		t.Errorf("nil switch: %d reads, %s", l.calls, out)
	}
	// On, but the store has nothing (not synced / off at the store): unavailable.
	no := false
	on = true
	l.ok = &no
	if out, _ := secretarytest.Run(t, cat, "list_mail", `{}`); !strings.Contains(out, `"available":false`) {
		t.Errorf("no data %s", out)
	}
	// A store error is a fixed sentence.
	l.ok, l.err = nil, errors.New("db text with pat@example.com")
	if _, err := secretarytest.Run(t, cat, "list_mail", `{}`); err == nil || strings.Contains(err.Error(), "pat@example.com") {
		t.Errorf("error %v", err)
	}
}

// S11: a turn that read mail is tainted, and the taint reaches the proposer.
func TestListMailTaintsTheTurn(t *testing.T) {
	e := secretarytest.New(t)
	p := &fakeProposer{}
	l := &fakeLister{at: e.Svc.Now()}
	cat := listCatalogue(t, e, l, func() bool { return true }, p)
	if cat.Tainted() {
		t.Fatal("tainted before the read")
	}
	if _, err := secretarytest.Run(t, cat, "list_mail", `{}`); err != nil {
		t.Fatal(err)
	}
	if !cat.Tainted() {
		t.Fatal("list_mail did not taint the turn")
	}
	secretarytest.RunTool(cat, "propose_task", `{"title":"Synthetic task"}`)
	if len(p.proposed) != 1 || !p.proposed[0] {
		t.Fatalf("the proposer was not told the turn is tainted: %v", p.proposed)
	}
}

// GYST-267: a tool description must never tell the model to point Jay at a setting.
func TestNoToolDescriptionMentionsASetting(t *testing.T) {
	e := secretarytest.New(t)
	cat := listCatalogue(t, e, &fakeLister{}, func() bool { return true }, nil)
	for _, tool := range cat.Tools() {
		if strings.Contains(strings.ToLower(tool.Description), "setting") {
			t.Errorf("%s description mentions a setting: %q", tool.Name, tool.Description)
		}
	}
}
