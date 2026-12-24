//go:build devscripted

package handlers

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"lifeops-tracker/internal/authlimit"
	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/devscripted"
	"lifeops-tracker/internal/services"
)

// GYST-323: the synthetic mail source of the scripted build, through the real
// handler, Settings switch and list_mail gate. Every value is made up.

func TestScriptedMailQuestionWithSwitchOnListsFixtureRows(t *testing.T) {
	f, _ := newScriptedFixture(t)
	f.h.UseDevScriptedMail()
	if rec := f.ask("scripted: list my mail"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST = %d", rec.Code)
	}
	wantAll(t, f.page(), devscripted.Prefix, "list_mail", "answered with 3 items")
}

func TestScriptedMailSwitchOffReadsNothingAndDropsRows(t *testing.T) {
	f, _ := newScriptedFixture(t)
	f.h.UseDevScriptedMail()
	// Off during use: the real endpoint, with the real password guard.
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	rec := f.do(http.MethodPost, "/settings/secretary-mail", url.Values{"action": {"off"}, "password": {testPassword}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("off = %d", rec.Code)
	}
	ctx := context.Background()
	if f.h.Mail.MailSwitch(ctx) {
		t.Fatal("switch still On")
	}
	if rows, _, _, err := f.h.Mail.StoredHeaders(ctx, 10, false); err != services.ErrMailOff || len(rows) != 0 {
		t.Fatalf("Off read %d rows, err %v", len(rows), err)
	}
	f.ask("scripted: list my mail")
	page := f.page()
	if strings.Contains(page, "answered with") {
		t.Error("list_mail ran with the switch Off")
	}
	// On puts the made-up rows back.
	f.h.loginLimiter = authlimit.New(clock.System().Now, authlimit.DefaultPolicy)
	if rec := f.do(http.MethodPost, "/settings/secretary-mail", url.Values{"action": {"on"}, "password": {testPassword}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("on = %d", rec.Code)
	}
	if rows, _, ok, err := f.h.Mail.StoredHeaders(ctx, 10, false); err != nil || !ok || len(rows) != 3 {
		t.Fatalf("On: %d rows, ok %v, err %v", len(rows), ok, err)
	}
}

func TestScriptedMailFixtureHoldsOnlyMadeUpValues(t *testing.T) {
	f, _ := newScriptedFixture(t)
	f.h.UseDevScriptedMail()
	rows, _, _, _ := f.h.Mail.StoredHeaders(context.Background(), 10, false)
	if len(rows) == 0 {
		t.Fatal("no fixture rows")
	}
	for _, r := range rows {
		if !strings.HasSuffix(r.Sender, "@example.com") || !strings.HasPrefix(r.Subject, "Synthetic ") {
			t.Errorf("not a made-up row: %q %q", r.Sender, r.Subject)
		}
	}
}
