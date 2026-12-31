package assistant_test

import (
	"fmt"
	"testing"
	"time"

	"lifeops-tracker/internal/secretary/secretarytest"
)

// GYST-323 (Jay's Q485 answer): a reply built from mail headers is kept 48 hours.
// A question whose reply looked at list_mail goes after 48 hours; a mail reply
// younger than that and an older reply that did not look at mail stay.
func TestPruneMailKeepsRepliesFor48Hours(t *testing.T) {
	r := newRig(t, text("ok"))
	repo := r.env.Svc.Repo
	now := r.env.Svc.Now()
	add := func(q string, age time.Duration, looked []string) {
		at := now.Add(-age)
		id, err := repo.AddAssistantQuestion(q, at)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.AddAssistantReply(id, q+" reply", "answer", looked, 0, false, at); err != nil {
			t.Fatal(err)
		}
	}
	add("mail old", 49*time.Hour, []string{"get_day_brief", "list_mail"})
	add("mail fresh", 47*time.Hour, []string{"list_mail"})
	add("plain old", 49*time.Hour, []string{"list_tasks"})
	add("not mail by name", 49*time.Hour, []string{"list_mailing"})
	before := secretarytest.DumpTables(t, r.env.DB)
	if n, err := r.svc.PruneMail(); err != nil || n != 0 { // the first look only sets the mark
		t.Fatalf("first look pruned %d, err %v", n, err)
	}
	n, err := r.svc.PruneMail()
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
	if got := r.turns(); got != 6 {
		t.Fatalf("turns left %d, want 6", got)
	}
	if changed := secretarytest.Changed(before, secretarytest.DumpTables(t, r.env.DB)); fmt.Sprint(changed) != "[assistant_turns]" {
		t.Fatalf("prune changed %v", changed)
	}
}

// A clock that jumped forward prunes no mail reply either.
func TestPruneMailSkipsOnClockJump(t *testing.T) {
	r := newRig(t, text("ok"))
	repo := r.env.Svc.Repo
	id, _ := repo.AddAssistantQuestion("mail", r.env.Svc.Now())
	_ = repo.AddAssistantReply(id, "reply", "answer", []string{"list_mail"}, 0, false, r.env.Svc.Now())
	if _, err := r.svc.PruneMail(); err != nil {
		t.Fatal(err)
	}
	r.env.SetNow(r.env.Svc.Now().AddDate(0, 0, 10))
	if n, err := r.svc.PruneMail(); err != nil || n != 0 {
		t.Fatalf("pruned %d after a clock jump, err %v", n, err)
	}
}

// GYST-323 security review: after a forward clock jump the hourly mail look must
// not hide the jump from the daily 365-day prune. With one shared mark the mail
// look moved it and the daily look then deleted the whole chat.
func TestMailPruneDoesNotHideAClockJumpFromTheDailyPrune(t *testing.T) {
	r := newRig(t, text("ok"))
	repo := r.env.Svc.Repo
	id, _ := repo.AddAssistantQuestion("plain", r.env.Svc.Now().AddDate(0, 0, -200))
	_ = repo.AddAssistantReply(id, "reply", "answer", []string{"list_tasks"}, 0, false, r.env.Svc.Now().AddDate(0, 0, -200))
	if _, err := r.svc.Prune(); err != nil { // daily mark
		t.Fatal(err)
	}
	if _, err := r.svc.PruneMail(); err != nil { // hourly mark
		t.Fatal(err)
	}
	r.env.SetNow(r.env.Svc.Now().AddDate(0, 0, 200)) // the jump: the row now looks 400 days old
	if _, err := r.svc.PruneMail(); err != nil {     // the hourly look comes first
		t.Fatal(err)
	}
	if n, err := r.svc.Prune(); err != nil || n != 0 {
		t.Fatalf("the daily prune deleted %d after a clock jump, err %v", n, err)
	}
	if r.turns() != 2 {
		t.Fatalf("turns left %d, want 2", r.turns())
	}
}
