package secretary_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/secretary/secretarytest"
)

// GYST-308: the brief's mail section is the stored unread count and nothing else
// (Q1 not yet answered by Jay; option A, count only). Every sender, subject and snippet below is made up.

type fakeMail struct {
	u     secretary.MailUnread
	err   error
	asked int
}

func (f *fakeMail) Unread(context.Context) (secretary.MailUnread, error) {
	f.asked++
	return f.u, f.err
}

func mailCatalogue(t *testing.T, e *secretarytest.Env, src *fakeMail, connected bool) *secretary.Catalogue {
	t.Helper()
	deps := secretary.Deps{Service: e.Svc, Health: secretarytest.FakeHealth{}, Budget: time.Second}
	if src != nil {
		deps.Mail = src
		deps.Syncers = map[string]secretary.Syncer{secretary.SourceMail: secretary.StoredMailSyncer(src, func() bool { return connected })}
	}
	cat, err := secretary.New(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Wait)
	return cat
}

func TestBriefMailUnreadIsTheStoredCount(t *testing.T) {
	e := secretarytest.New(t)
	at := e.Svc.Now().Add(-2 * time.Minute)
	for _, tc := range []struct {
		name string
		u    secretary.MailUnread
		want any
	}{
		{"a count", secretary.MailUnread{Count: 12, At: at, Synced: true}, float64(12)},
		{"zero is a real zero", secretary.MailUnread{Count: 0, At: at, Synced: true}, float64(0)},
		{"more than counted", secretary.MailUnread{Count: 1000, More: true, At: at, Synced: true}, "1000+"},
		{"never synced is null, not zero", secretary.MailUnread{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &fakeMail{u: tc.u}
			_, m := build(t, mailCatalogue(t, e, src, true), "today")
			mail := m["mail"].(map[string]any)
			if mail["connected"] != true || mail["unread"] != tc.want {
				t.Fatalf("mail %v", mail)
			}
			if tc.u.Synced {
				if mail["as_of"] == nil || mail["stale"] != false {
					t.Errorf("as_of/stale %v", mail)
				}
				if m["sync"].(map[string]any)["mail"] != mail["as_of"] {
					t.Errorf("sync.mail %v vs %v", m["sync"], mail["as_of"])
				}
			}
		})
	}
}

func TestBriefMailIsNullWhenNotConnectedOrUnreadable(t *testing.T) {
	e := secretarytest.New(t)
	at := e.Svc.Now().Add(-time.Minute)
	src := &fakeMail{u: secretary.MailUnread{Count: 9, At: at, Synced: true}}
	// Not connected: the stored count is not read and not shown.
	_, m := build(t, mailCatalogue(t, e, src, false), "today")
	if mail := m["mail"].(map[string]any); mail["connected"] != false || mail["unread"] != nil {
		t.Errorf("not connected: %v", mail)
	}
	// A read error is unknown, never an empty mailbox.
	bad := &fakeMail{err: errors.New("db text with " + "pat.planted@leakscan-only.test")}
	raw, m := build(t, mailCatalogue(t, e, bad, true), "today")
	if mail := m["mail"].(map[string]any); mail["unread"] != nil {
		t.Errorf("read error: %v", mail)
	}
	if strings.Contains(string(raw), "planted") {
		t.Error("the read error reached the brief")
	}
	// A stale copy (older than 10 minutes) says stale and is still shown.
	old := &fakeMail{u: secretary.MailUnread{Count: 3, At: e.Svc.Now().Add(-time.Hour), Synced: true}}
	_, m = build(t, mailCatalogue(t, e, old, true), "today")
	if mail := m["mail"].(map[string]any); mail["stale"] != true || mail["unread"] != float64(3) {
		t.Errorf("stale: %v", mail)
	}
}

// A turn never syncs the mail: the slot has Connected and LastSync only.
func TestMailSlotHasNoSync(t *testing.T) {
	src := &fakeMail{u: secretary.MailUnread{Count: 1, Synced: true}}
	slot := secretary.StoredMailSyncer(src, func() bool { return true })
	if slot.Sync != nil || slot.Connected == nil || slot.LastSync == nil {
		t.Fatalf("slot %+v", slot)
	}
}

// Count only: no tool and no brief field carries a sender, subject or snippet,
// whatever sits in the mail tables, for Zoho and Gmail rows alike. The tool list
// has no mail tool, and the whole brief and every tool's answer are searched for
// the made-up text a mailbox would hold.
func TestNoToolOrBriefFieldCarriesMailText(t *testing.T) {
	e := secretarytest.New(t)
	planted := []string{"FICTIONAL-SUBJECT-5521", "Fictional Sender Name", "pat.planted@leakscan-only.test", "snippet"}
	src := &fakeMail{u: secretary.MailUnread{Count: 4, At: e.Svc.Now().Add(-time.Minute), Synced: true}}
	cat := mailCatalogue(t, e, src, true)
	for _, tool := range cat.Tools() {
		if strings.Contains(tool.Name, "mail") && tool.Name != "get_connected_accounts" {
			t.Errorf("a mail tool exists: %s", tool.Name)
		}
		if tool.Name == "get_day_brief" || tool.Name == "get_connected_accounts" {
			out, err := secretarytest.Run(t, cat, tool.Name, `{}`)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range planted {
				if strings.Contains(out, p) {
					t.Errorf("%s carries %q", tool.Name, p)
				}
			}
		}
	}
	raw, _ := build(t, cat, "today")
	for _, p := range planted {
		if strings.Contains(string(raw), p) {
			t.Errorf("the brief carries %q", p)
		}
	}
	if !strings.Contains(string(raw), `"unread":4`) {
		t.Errorf("brief %s", raw)
	}
}
