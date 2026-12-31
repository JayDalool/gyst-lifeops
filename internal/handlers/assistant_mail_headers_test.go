package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// GYST-323: mail headers under the owner's standing authorization. The switch in
// Settings is the authorization; there is no card and no per-question step. Every
// sender and subject is made up.

const (
	hdrSender  = "pat@example.com"
	hdrSubject = "Synthetic invoice 42"
)

// mailHeaderFixture connects a Zoho account, stores two synthetic headers and
// turns the Secretary on. The model replies with the given texts in order.
func mailHeaderFixture(t *testing.T, switchOn bool, replies ...string) (*secFixture, *services.ZohoMailSyncer) {
	t.Helper()
	ctx := context.Background()
	f := integFixture(t)
	f.net.replies = replies
	oc, err := services.NewOAuthConnector(f.env.Svc, connectBase, "ca")
	if err != nil {
		t.Fatal(err)
	}
	oc.Next = &countingIdP{}
	f.h.OAuth = oc
	sdb, err := db.OpenSync(filepath.Join(t.TempDir(), "sync.db"), filepath.Join("..", "..", "migrations_sync"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	store := repository.NewMailStore(sdb)
	syncer := services.NewZohoMailSyncer(oc, store)
	f.h.Mail = syncer
	ref := addZohoAccount(t, f, oc)
	now := f.env.Svc.Now()
	if err := store.SetMailSwitch(ctx, true, now); err != nil {
		t.Fatal(err)
	}
	rows := []repository.MailHeader{
		{Sender: hdrSender, Subject: hdrSubject, Received: now.Add(-time.Hour), Unread: true},
		{Sender: "lee@example.com", Subject: "Synthetic lunch", Received: now.Add(-2 * time.Hour)},
	}
	if err := store.ReplaceSnapshot(ctx, services.IntegrationZohoMail, ref, 1, false, rows, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !switchOn {
		if err := store.SetMailSwitch(ctx, false, now); err != nil {
			t.Fatal(err)
		}
	}
	f.on()
	return f, syncer
}

func (n *secNet) anyBodyHas(s string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, b := range n.bodies {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

// offers reports whether request i lists the tool by name (the system rules text
// mentions list_mail, so a plain substring search would always hit).
func (n *secNet) offers(i int, tool string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	var req struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if json.Unmarshal([]byte(n.bodies[i]), &req) != nil {
		return false
	}
	for _, t := range req.Tools {
		if t.Name == tool {
			return true
		}
	}
	return false
}

func (n *secNet) body(i int) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.bodies[i]
}

// Standing authorization: switch On and a mail question; the model calls
// list_mail and gets both strings as untrusted envelopes, with no card and no
// confirm step. The first request, made before any tool ran, holds neither string.
func TestMailQuestionWithSwitchOnReadsHeadersWithNoCard(t *testing.T) {
	f, _ := mailHeaderFixture(t, true, secTool("list_mail"), secText("Two messages."))
	if rec := f.ask("Do I have new email?"); rec.Code != http.StatusSeeOther {
		t.Fatalf("ask = %d", rec.Code)
	}
	if f.net.count() != 2 {
		t.Fatalf("%d provider requests", f.net.count())
	}
	if !f.net.offers(0, "list_mail") {
		t.Error("list_mail was not offered for a mail question")
	}
	if strings.Contains(f.net.body(0), hdrSender) || strings.Contains(f.net.body(0), hdrSubject) {
		t.Error("a header reached the first request, before the tool ran")
	}
	res := f.net.lastToolResult(1)
	for _, want := range []string{hdrSender, hdrSubject, `untrusted`} {
		if !strings.Contains(res, want) {
			t.Errorf("tool result lacks %q", want)
		}
	}
	// No allow step exists.
	for _, p := range []string{"/assistant/mail-allow", "/settings/mail-allow"} {
		if rec := f.do(http.MethodPost, p, url.Values{"x": {"y"}}); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", p, rec.Code)
		}
	}
	if f.count(`SELECT COUNT(*) FROM approval_requests`) != 0 {
		t.Error("a card or approval row was made")
	}
}

// KEY TEST: switch Off (or the row missing), mail question: list_mail is not in
// the tool list and no request to the provider holds a header.
func TestMailQuestionWithSwitchOffSendsNothing(t *testing.T) {
	for _, name := range []string{"off", "missing row"} {
		t.Run(name, func(t *testing.T) {
			f, syncer := mailHeaderFixture(t, false, secTool("list_mail"), secText("Mail is off."))
			if name == "missing row" {
				// A reset sync.db: no row at all.
				if syncer.MailSwitch(context.Background()) {
					t.Fatal("reads On")
				}
			}
			f.ask("Any unread email in my inbox?")
			// Request 0 is made before any tool ran: the tool list alone is in it.
			if f.net.count() == 0 || f.net.offers(0, "list_mail") {
				t.Error("list_mail was offered with the switch Off")
			}
			for _, bad := range []string{hdrSender, hdrSubject, "lee@example.com", "Synthetic lunch"} {
				if f.net.anyBodyHas(bad) {
					t.Errorf("%q reached the provider with the switch Off", bad)
				}
			}
		})
	}
}

// Switch On but not a mail question: the tool is not offered and nothing is sent.
func TestNonMailQuestionNeverOffersListMail(t *testing.T) {
	f, _ := mailHeaderFixture(t, true, secText("Nothing due."))
	f.ask("What is due today?")
	if f.net.count() != 1 {
		t.Fatalf("%d requests", f.net.count())
	}
	if f.net.offers(0, "list_mail") {
		t.Error("list_mail was offered for a non-mail question")
	}
	if f.net.anyBodyHas(hdrSender) || f.net.anyBodyHas(hdrSubject) {
		t.Error("a header reached the provider for a non-mail question")
	}
}

// A reply built from mail is never re-sent: the next turn's request holds neither
// string, though the earlier reply is still on screen.
func TestMailRepliesAreNeverResent(t *testing.T) {
	f, _ := mailHeaderFixture(t, true, secTool("list_mail"), secText("pat@example.com wrote about Synthetic invoice 42."), secText("Fine."))
	f.ask("Show my email")
	if f.count(`SELECT COUNT(*) FROM assistant_turns WHERE role = 'assistant' AND looked_at LIKE '%list_mail%'`) != 1 {
		t.Fatal("the mail reply was not stored with list_mail as looked at")
	}
	f.ask("What is due today?")
	if f.net.count() != 3 {
		t.Fatalf("%d requests", f.net.count())
	}
	if strings.Contains(f.net.body(2), hdrSender) || strings.Contains(f.net.body(2), hdrSubject) {
		t.Error("a mail-built reply was sent to the provider again")
	}
}

// The mail switch endpoint: guards, audit rows with no detail, Off deletes the
// stored headers.
func TestMailSwitchEndpoint(t *testing.T) {
	ctx := context.Background()
	f, syncer := mailHeaderFixture(t, true, secText("x"))
	post := func(action, pw string) *httptest.ResponseRecorder {
		f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
		return f.do(http.MethodPost, "/settings/secretary-mail", url.Values{"action": {action}, "password": {pw}})
	}
	if rec := post("off", "nope"); rec.Code != http.StatusUnauthorized || !syncer.MailSwitch(ctx) {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/settings/secretary-mail", url.Values{"action": {"off"}, "password": {testPassword}},
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }); rec.Code != http.StatusForbidden || !syncer.MailSwitch(ctx) {
		t.Fatalf("cross-site: %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/settings/secretary-mail", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", rec.Code)
	}
	if rec := post("maybe", testPassword); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown action = %d", rec.Code)
	}
	if rec := post("off", testPassword); rec.Code != http.StatusSeeOther || syncer.MailSwitch(ctx) {
		t.Fatalf("off: %d", rec.Code)
	}
	if rows, _, _, err := syncer.Store.ListHeaders(ctx, services.IntegrationZohoMail, f.mailRef(t), 10, false); err != nil || len(rows) != 0 {
		t.Errorf("headers after Off: %d %v", len(rows), err)
	}
	if rec := post("on", testPassword); rec.Code != http.StatusSeeOther || !syncer.MailSwitch(ctx) {
		t.Fatalf("on: %d", rec.Code)
	}
	for _, a := range []string{"secretary.mail_off", "secretary.mail_on"} {
		if n := f.count(`SELECT COUNT(*) FROM audit_events WHERE action = ? AND COALESCE(detail, '') = ''`, a); n != 1 {
			t.Errorf("%d %s rows with an empty detail", n, a)
		}
	}
	if strings.Contains(f.logs.String(), hdrSubject) || strings.Contains(f.logs.String(), hdrSender) {
		t.Error("a header reached the logs")
	}
	if f.net.count() != 0 {
		t.Error("the switch made an AI request")
	}
}

// Settings shows the Mail card with its state, what is read and a link to
// disconnect.
func TestSettingsShowsTheMailCard(t *testing.T) {
	f, syncer := mailHeaderFixture(t, true, secText("x"))
	body := f.do(http.MethodGet, "/settings", nil).Body.String()
	for _, want := range []string{`id="secretary-mail"`, `data-secretary-mail-state="on"`, "sender, subject, time and read state", "Message text is never read or stored", "Turn mail off", `href="/settings#integrations"`} {
		if !strings.Contains(body, want) {
			t.Errorf("card lacks %q", want)
		}
	}
	syncer.SetMailSwitch(context.Background(), false)
	if body = f.do(http.MethodGet, "/settings", nil).Body.String(); !strings.Contains(body, `data-secretary-mail-state="off"`) || !strings.Contains(body, "Turn mail on") {
		t.Error("the card does not show Off")
	}
}

// The stored headers have exactly one reader outside the store: this adapter.
func (f *secFixture) mailRef(t *testing.T) string {
	t.Helper()
	a, err := f.env.Svc.Repo.GetAccountByLabel(context.Background(), services.IntegrationZohoMail, services.LabelCompany)
	if err != nil || a == nil {
		t.Fatalf("no account: %v", err)
	}
	return a.AccountRef
}

// GYST-323 security review (S11): a task suggested in a turn that read mail is
// NOT refused. It becomes a card Jay confirms, saved as tainted, so the app
// treats its title as untrusted text.
func TestTaskSuggestedAfterListMailIsATaintedCard(t *testing.T) {
	f, _ := mailHeaderFixture(t, true, secTool("list_mail"),
		secMsg("tool_use", `[`+secToolInput("tu_2", "propose_task", `{"title":"Reply about invoice"}`)+`]`), secText("Done."))
	f.ask("Do I have new email?")
	if n := f.count(`SELECT COUNT(*) FROM approval_requests WHERE tainted = 1`); n != 1 {
		t.Fatalf("%d tainted task cards, want 1", n)
	}
}
