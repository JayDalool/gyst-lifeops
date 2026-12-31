package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/spendmeter"
)

// GYST-199 PR B: the AI spending card, the correction form, the Coach warning.
// Every amount, model and key here is fictional.

var spendNow = time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

type spendFixture struct {
	*aiFixture
	db     *sql.DB
	ledger *spendmeter.Ledger
}

func newSpendFixture(t *testing.T) *spendFixture {
	t.Helper()
	database := migratedTestDB(t)
	h := New(services.New(repository.New(database)), "../../web/templates")
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h.Auth = services.AuthConfig{PasswordHash: string(hash)}
	f := &aiFixture{h: h, logs: &bytes.Buffer{}, keyPath: t.TempDir() + "/ai_settings.key"}
	h.Logger = slog.New(slog.NewTextHandler(f.logs, nil))
	h.Service.AIKeyPath = f.keyPath
	ledger := spendmeter.NewLedger(database, clock.Clock{Now: func() time.Time { return spendNow }})
	h.Ledger = ledger
	f.cookie = signIn(t, h)
	return &spendFixture{aiFixture: f, db: database, ledger: ledger}
}

// seed adds one ledger row and moves it to its final state, as the transport
// does. settled is the settled amount (micro-USD); -1 means none.
func (f *spendFixture) seed(t *testing.T, agent, model, state string, reserved, settled int64, age time.Duration) int64 {
	t.Helper()
	created := clock.FormatInstant(spendNow.Add(-age))
	res, err := f.db.Exec(`INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES (?, 'x', 'anthropic', ?, 'normal', 'reserved', ?, '2026-12-13', 1, ?, ?)`, agent, model, reserved, created,
		spendNow.Add(-age).In(clock.Clock{}.Location()).Format("2006-01"))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if state == "reserved" {
		return id
	}
	var amount, inTok, outTok, served any
	if settled >= 0 {
		amount = settled
	}
	var settledAt any = created
	switch state {
	case "settled":
		inTok, outTok, served = 1, 1, model
	case "expired":
		settledAt = nil
	}
	if _, err := f.db.Exec(`UPDATE ai_spend_ledger SET state = ?, settled_micro = ?, settled_at = ?,
		input_tokens = ?, output_tokens = ?, served_model = ? WHERE id = ?`,
		state, amount, settledAt, inTok, outTok, served, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *spendFixture) settings(t *testing.T) string { return getSettings(t, f.h, f.cookie) }

func (f *spendFixture) correct(t *testing.T, fields url.Values, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/settings/ai/correct", strings.NewReader(fields.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(f.cookie)
	// The request log middleware gives every real request an id.
	req = req.WithContext(context.WithValue(req.Context(), requestIDKey{}, "0a1b2c3d4e5f6071"))
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(rec, req)
	return rec
}

func correctForm(row int64, amount, reason, password string) url.Values {
	return url.Values{"row": {strconv.FormatInt(row, 10)}, "amount": {amount}, "reason": {reason}, "password": {password}}
}

func (f *spendFixture) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantAll(t *testing.T, page string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(page, p) {
			t.Errorf("page is missing %q", p)
		}
	}
}

func wantNone(t *testing.T, page string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(page, p) {
			t.Errorf("page has %q", p)
		}
	}
}

const telephoneRow = "Telephone: not set up. Limit US$8.00 a month, separate from AI."

func TestSettingsSpendNoSpendShowsRealZero(t *testing.T) {
	f := newSpendFixture(t)
	page := f.settings(t)
	wantAll(t, page, "AI spending", "This month: US$0.00", "C$0.00", `data-spend-level="none"`,
		"No AI spending this month.", "No reading yet.", "No amounts are held.", telephoneRow, "<progress")
	wantNone(t, page, "A request is in flight", "paused", "Correct this row")
}

func TestSettingsSpendLevels(t *testing.T) {
	cases := []struct {
		name    string
		settled int64
		level   string
		text    string
		amount  string
	}{
		{"normal", 5_000_000, "normal", "Within the US$15.00 warning line.", "US$5.00"},
		{"just under the warning", 14_990_000, "normal", "Within the US$15.00 warning line.", "US$14.99"},
		{"warning at 15", 15_000_000, "warning", "Warning: past US$15.00 this month.", "US$15.00"},
		{"stopped at 20", 20_000_000, "stopped20", "Stopped at US$20.00: questions and photos are refused until the 1st.", "US$20.00"},
		{"stopped at 30", 30_000_000, "stopped30", "Stopped at US$30.00: all AI is refused until the 1st.", "US$30.00"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newSpendFixture(t)
			f.seed(t, "coach", "claude-sonnet-5-5", "settled", c.settled, c.settled, time.Hour)
			page := f.settings(t)
			wantAll(t, page, `data-spend-level="`+c.level+`"`, c.text, "This month: "+c.amount, "Last reading: "+c.amount, telephoneRow)
		})
	}
}

// GYST-203 c3 (Jay's wording, 2026-11-30): the ledger can't tell included
// credits from paid spend, so the card says so and points to the Console.
func TestSettingsSpendSaysItCannotTellCreditsFromPaid(t *testing.T) {
	f := newSpendFixture(t)
	wantAll(t, f.settings(t), "Estimated use at list price.", "can't tell included credits from paid", "Billing page in the Console is the record")
	f2 := newSpendFixture(t)
	f2.seed(t, "coach", "claude-sonnet-5-5", "settled", 5_000_000, 5_000_000, time.Hour)
	if _, err := f2.db.Exec(`DROP TABLE ai_spend_corrections`); err != nil {
		t.Fatal(err)
	}
	wantNone(t, f2.settings(t), "list price")
}

func TestSettingsSpendBarIsCappedAtThirty(t *testing.T) {
	f := newSpendFixture(t)
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 31_000_000, 31_000_000, time.Hour)
	wantAll(t, f.settings(t), `max="30" value="30.00"`)
}

func TestSettingsSpendInFlightHeldPausedAndAboveEstimate(t *testing.T) {
	f := newSpendFixture(t)
	// Oldest first: the breaker reads newest to oldest and stops at a settled row.
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 100_000, 150_000, 2*time.Hour)
	f.seed(t, "coach", "claude-sonnet-5-5", "reserved", 400_000, -1, time.Minute)
	if page := f.settings(t); !strings.Contains(page, "A request is in flight") {
		t.Error("in-flight state missing")
	}
	for i := 0; i < 3; i++ {
		f.seed(t, "camera", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Duration(5-i)*time.Minute)
	}
	page := f.settings(t)
	wantAll(t, page, "Amounts held", "Photo · claude-sonnet-5-5 · held US$2.50", "Correct this row",
		"AI is paused because several answers in a row were unclear", "cost more than the estimate held", "/settings/ai/correct")
	if n := strings.Count(page, "held US$2.50"); n != 3 {
		t.Errorf("held rows listed = %d, want 3", n)
	}
}

func TestSettingsSpendNoPriceAndOpus(t *testing.T) {
	f := newSpendFixture(t)
	// OpenAI with blank models resolves to gpt-5.6-sol, which has no price row.
	if rec := f.post(t, aiForm_("save", testPassword, fakeAIKey)); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	if err := f.h.Service.SaveAISettings(services.AISettingsInput{Provider: "openai", APIKey: fakeAIKey}); err != nil {
		t.Fatal(err)
	}
	wantAll(t, f.settings(t), "No verified price for gpt-5.6-sol, so AI chat is refused", "Photos are refused with OpenAI (gpt-6.1-sol): no image price is published. Use Anthropic for photos.")
	wantNone(t, f.settings(t), "No verified price for gpt-5.6-sol, so AI photos")

	if err := f.h.Service.SaveAISettings(services.AISettingsInput{Provider: "anthropic", ChatModel: "claude-opus-5-5", APIKey: fakeAIKey}); err != nil {
		t.Fatal(err)
	}
	page := f.settings(t)
	wantAll(t, page, "Opus is on for chat (claude-opus-5-5), set in Settings.")
	wantNone(t, page, "Opus is on for photos", "No verified price")

	if err := f.h.Service.SaveAISettings(services.AISettingsInput{Provider: "anthropic", PhotoModel: "claude-opus-5-5", APIKey: fakeAIKey}); err != nil {
		t.Fatal(err)
	}
	page = f.settings(t)
	wantAll(t, page, "Opus is on for photos (claude-opus-5-5)")
	wantNone(t, page, "Opus is on for chat")
}

func TestSettingsSpendEnvironmentManaged(t *testing.T) {
	f := newSpendFixture(t)
	f.h.AIEnvManaged = true
	f.h.Coach = healthcoach.NewAnthropic("sk-test-FAKE", "claude-opus-5-5", spendmeter.Unwired)
	f.h.AIEnvChatModel = "claude-opus-5-5"
	page := f.settings(t)
	wantAll(t, page, "The server environment configures the provider. You can still correct held amounts here.",
		"Opus is on for chat (claude-opus-5-5), set by the server environment.")
}

func TestSettingsSpendReadErrorShowsNoAmount(t *testing.T) {
	f := newSpendFixture(t)
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 5_000_000, 5_000_000, time.Hour)
	if _, err := f.db.Exec(`DROP TABLE ai_spend_corrections`); err != nil {
		t.Fatal(err)
	}
	page := f.settings(t)
	wantAll(t, page, "The spending record can&#39;t be read. No amount is shown and AI is refused until it can be.", telephoneRow)
	wantNone(t, page, "This month:", "US$5.00", "<progress", "Amounts held")
}

func TestSettingsSpendCADNotShownWhenTheRateIsBad(t *testing.T) {
	oldRate, oldDate := cadRate, cadRateDate
	t.Cleanup(func() { cadRate, cadRateDate = oldRate, oldDate })
	bad := map[string]struct {
		rate float64
		date string
	}{
		"zero": {0, oldDate}, "negative": {-1, oldDate}, "NaN": {math.NaN(), oldDate}, "future": {1.4, "2027-01-01"}, "missing date": {1.4, ""},
	}
	for name, b := range bad {
		t.Run(name, func(t *testing.T) {
			cadRate, cadRateDate = b.rate, b.date
			f := newSpendFixture(t)
			f.seed(t, "coach", "claude-sonnet-5-5", "settled", 16_000_000, 16_000_000, time.Hour)
			page := f.settings(t)
			wantAll(t, page, "This month: US$16.00", "CAD not shown.", `data-spend-level="warning"`)
			wantNone(t, page, "C$")
		})
	}
	// The decision is unchanged by the rate: counted spend is the same.
	if got, _ := newSpendFixture(t).ledger.Counted(context.Background()); got != 0 {
		t.Errorf("counted = %d", got)
	}
}

func TestSettingsSpendCADStatesRateSourceAndDate(t *testing.T) {
	f := newSpendFixture(t)
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 10_000_000, 10_000_000, time.Hour)
	wantAll(t, f.settings(t), "C$14.25", "1.4247", "Bank of Canada daily average USD/CAD", "2026-11-27", "Limits are in USD")
}

func TestCoachPageShowsTheWarningFromFifteen(t *testing.T) {
	f := newSpendFixture(t)
	f.h.Coach = &envCoach{}
	get := func() string {
		req := httptest.NewRequest(http.MethodGet, "/health/coach", nil)
		req.AddCookie(f.cookie)
		rec := httptest.NewRecorder()
		f.h.Authenticated().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("coach = %d", rec.Code)
		}
		return rec.Body.String()
	}
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 14_990_000, 14_990_000, time.Hour)
	wantNone(t, get(), "coach-spend-warning")
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 10_000, 10_000, time.Hour)
	wantAll(t, get(), "coach-spend-warning", "AI spending this month is US$15.00, past the US$15.00 warning.")
}

func TestCorrectionLowersAHeldRowAndRedirects(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	rec := f.correct(t, correctForm(id, "0.40", "billed_less", testPassword))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/settings?spend=corrected#ai-spend" {
		t.Fatalf("correct = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections WHERE corrected_micro = 400000`); n != 1 {
		t.Errorf("corrections = %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'settings.ai_usage.correct' AND detail = 'held=2500000 corrected=400000'`); n != 1 {
		t.Errorf("audit rows = %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'settings.ai_usage.correct' AND actor_ref LIKE 'session:%' AND ingress <> '' AND request_id = '0a1b2c3d4e5f6071'`); n != 1 {
		t.Errorf("audit row without the real actor, ingress and request id: %d", n)
	}
	if got, _ := f.ledger.Counted(context.Background()); got != 400_000 {
		t.Errorf("counted = %d, want 400000", got)
	}
	// The ledger row itself is untouched (append-only).
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_ledger WHERE state = 'unclear' AND reserved_micro = 2500000`); n != 1 {
		t.Error("the ledger row changed")
	}
	req := httptest.NewRequest(http.MethodGet, strings.Split(rec.Header().Get("Location"), "#")[0], nil)
	req.AddCookie(f.cookie)
	page := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(page, req)
	wantAll(t, page.Body.String(), spendMsgCorrected, "This month: US$0.40")
}

func TestCorrectionToZero(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "camera", "claude-sonnet-5-5", "expired", 1_000_000, -1, time.Hour)
	if rec := f.correct(t, correctForm(id, "0", "not_billed", testPassword)); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if got, _ := f.ledger.Counted(context.Background()); got != 0 {
		t.Errorf("counted = %d", got)
	}
}

func TestCorrectionWrongPasswordWritesOnlyReauthFailed(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	before := f.count(t, `SELECT COUNT(*) FROM audit_events`)
	rec := f.correct(t, correctForm(id, "0.40", "billed_less", "not the password"))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), spendMsgPassword) {
		t.Fatalf("wrong password = %d: %s", rec.Code, rec.Body.String())
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections`); n != 0 {
		t.Errorf("corrections = %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_events`); n != before+1 {
		t.Errorf("audit rows went %d -> %d, want one more", before, n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'reauth.failed'`); n != 1 {
		t.Errorf("reauth.failed rows = %d", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM audit_events WHERE action = 'settings.ai_usage.correct'`); n != 0 {
		t.Error("a correction audit row exists")
	}
	// The form is redrawn with the row still listed.
	wantAll(t, rec.Body.String(), "Correct this row")
}

func TestCorrectionIsThrottledLikeAISettings(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	var last int
	for i := 0; i < 8; i++ {
		last = f.correct(t, correctForm(id, "0.40", "billed_less", "wrong")).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after repeated failures status = %d, want 429", last)
	}
	rec := f.correct(t, correctForm(id, "0.40", "billed_less", testPassword))
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), throttledMessage) {
		t.Errorf("right password while blocked = %d", rec.Code)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections`); n != 0 {
		t.Error("a correction was written while throttled")
	}
}

func TestCorrectionSameOriginOnly(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	for name, mutate := range map[string]func(*http.Request){
		"sec-fetch-site": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"origin":         func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
	} {
		if rec := f.correct(t, correctForm(id, "0.40", "billed_less", testPassword), mutate); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", name, rec.Code)
		}
	}
	// The handler enforces it itself, not only the session middleware.
	req := httptest.NewRequest(http.MethodPost, "/settings/ai/correct", strings.NewReader(correctForm(id, "0.40", "billed_less", testPassword).Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	f.h.aiSpendCorrectPost(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("direct handler status = %d, want 403", rec.Code)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections`); n != 0 {
		t.Error("a cross-origin post wrote a correction")
	}
}

func TestCorrectionNeedsASessionAndPOST(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	req := httptest.NewRequest(http.MethodPost, "/settings/ai/correct", strings.NewReader(correctForm(id, "0.40", "billed_less", testPassword).Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(rec, req)
	if rec.Code == http.StatusSeeOther && rec.Header().Get("Location") == "/settings?spend=corrected#ai-spend" {
		t.Error("signed out: the correction went through")
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections`); n != 0 {
		t.Error("signed out: a correction was written")
	}
	get := httptest.NewRequest(http.MethodGet, "/settings/ai/correct", nil)
	get.AddCookie(f.cookie)
	rec = httptest.NewRecorder()
	f.h.Authenticated().ServeHTTP(rec, get)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Errorf("GET = %d allow %q", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestCorrectionRefusals(t *testing.T) {
	f := newSpendFixture(t)
	held := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	settled := f.seed(t, "coach", "claude-sonnet-5-5", "settled", 100_000, 100_000, time.Hour)
	reserved := f.seed(t, "coach", "claude-sonnet-5-5", "reserved", 100_000, -1, time.Minute)
	cases := []struct {
		name   string
		form   func() map[string][]string
		status int
		text   string
	}{
		{"amount above held", func() map[string][]string { return correctForm(held, "2.51", "billed_less", testPassword) }, http.StatusConflict, spendMsgRefused},
		{"settled row", func() map[string][]string { return correctForm(settled, "0.01", "billed_less", testPassword) }, http.StatusConflict, spendMsgRefused},
		{"reserved row", func() map[string][]string { return correctForm(reserved, "0.01", "billed_less", testPassword) }, http.StatusConflict, spendMsgRefused},
		{"unknown row", func() map[string][]string { return correctForm(9999, "0.01", "billed_less", testPassword) }, http.StatusConflict, spendMsgRefused},
		{"negative", func() map[string][]string { return correctForm(held, "-1", "billed_less", testPassword) }, http.StatusBadRequest, spendMsgAmount},
		{"exponent", func() map[string][]string { return correctForm(held, "1e3", "billed_less", testPassword) }, http.StatusBadRequest, spendMsgAmount},
		{"empty", func() map[string][]string { return correctForm(held, "", "billed_less", testPassword) }, http.StatusBadRequest, spendMsgAmount},
		{"too many decimals", func() map[string][]string { return correctForm(held, "0.1234567", "billed_less", testPassword) }, http.StatusBadRequest, spendMsgAmount},
		{"not billed with an amount", func() map[string][]string { return correctForm(held, "0.40", "not_billed", testPassword) }, http.StatusBadRequest, spendMsgNotBilled},
		{"bad reason", func() map[string][]string { return correctForm(held, "0.40", "because", testPassword) }, http.StatusBadRequest, spendMsgReason},
		{"bad row", func() map[string][]string {
			v := correctForm(held, "0.40", "billed_less", testPassword)
			v.Set("row", "abc")
			return v
		}, http.StatusBadRequest, spendMsgAmount},
	}
	for _, c := range cases {
		rec := f.correct(t, c.form())
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.text) {
			t.Errorf("%s: status %d, want %d with %q", c.name, rec.Code, c.status, c.text)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections`); n != 0 {
		t.Errorf("corrections = %d after refusals", n)
	}
}

func TestCorrectionSecondAttemptSaysAlreadyCorrected(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	if rec := f.correct(t, correctForm(id, "0.40", "billed_less", testPassword)); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
	rec := f.correct(t, correctForm(id, "0.10", "billed_less", testPassword))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), spendMsgAlready) {
		t.Errorf("second correction = %d", rec.Code)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM ai_spend_corrections`); n != 1 {
		t.Errorf("corrections = %d, want 1", n)
	}
}

func TestCorrectionWorksWhenTheEnvironmentManagesTheProvider(t *testing.T) {
	f := newSpendFixture(t)
	f.h.AIEnvManaged = true
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	if rec := f.correct(t, correctForm(id, "0.40", "billed_less", testPassword)); rec.Code != http.StatusSeeOther {
		t.Fatalf("env managed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCorrectionPageNeverCarriesThePassword(t *testing.T) {
	f := newSpendFixture(t)
	id := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, time.Hour)
	rec := f.correct(t, correctForm(id, "0.40", "billed_less", "wrong-"+testPassword))
	wantNone(t, rec.Body.String(), testPassword)
	wantNone(t, f.logs.String(), testPassword)
}

func TestParseConsoleAmount(t *testing.T) {
	good := map[string]int64{"0": 0, "1": 1_000_000, "1.25": 1_250_000, " 0.000001 ": 1, "12.5": 12_500_000, "007": 7_000_000}
	for in, want := range good {
		if got, ok := parseConsoleAmount(in); !ok || got != want {
			t.Errorf("%q = %d %v, want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", ".5", "-1", "+1", "1e3", "1,5", "1.0000001", "9999", "NaN", "1.2.3", "$1"} {
		if _, ok := parseConsoleAmount(in); ok {
			t.Errorf("%q was accepted", in)
		}
	}
}

// A CAD rate more than 90 days old is still shown, with a notice; a fresh one has none.
func TestSettingsSpendCADNoticeWhenTheRateIsOld(t *testing.T) {
	oldRate, oldDate := cadRate, cadRateDate
	t.Cleanup(func() { cadRate, cadRateDate = oldRate, oldDate })
	f := newSpendFixture(t)
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 10_000_000, 10_000_000, time.Hour)
	wantNone(t, f.settings(t), "more than 90 days old")
	cadRateDate = "2026-09-13" // exactly 91 days before spendNow
	wantAll(t, f.settings(t), "C$14.25", "This rate is more than 90 days old, so the CAD figure may be off.")
	cadRateDate = "2026-09-14" // 90 days: not yet
	wantNone(t, f.settings(t), "more than 90 days old")
}

// GYST-199 review (code p8 #8): the 90-day price notice shows at both ages, and
// the age changes no decision (the level, the room and the held list are the same).
func TestSettingsSpendPriceNoticeAtBothAges(t *testing.T) {
	old := spendPriceDate
	t.Cleanup(func() { spendPriceDate = old })
	f := newSpendFixture(t)
	f.seed(t, "coach", "claude-sonnet-5-5", "settled", 10_000_000, 10_000_000, time.Hour)
	notice := "The AI price table was read on"
	spendPriceDate = "2026-09-14" // 90 days before spendNow: not yet
	fresh := f.settings(t)
	wantNone(t, fresh, notice)
	spendPriceDate = "2026-09-13" // 91 days
	stale := f.settings(t)
	wantAll(t, stale, notice+" 2026-09-13, more than 90 days ago", "AI limits are unchanged")
	// Only the notice differs: level, amount and room are the same at both ages.
	wantAll(t, stale, `data-spend-level="normal"`, "This month: US$10.00", "US$10.00 is left before the US$20.00 line")
	wantAll(t, fresh, `data-spend-level="normal"`, "This month: US$10.00", "US$10.00 is left before the US$20.00 line")
	// The CAD age is always stated.
	wantAll(t, fresh, "days old)")
}

// Held rows carry the provider, the time and the row number, so two same-day
// rows are told apart and the right usage page is checked.
func TestSettingsSpendHeldRowsShowProviderTimeAndNumber(t *testing.T) {
	f := newSpendFixture(t)
	a := f.seed(t, "coach", "claude-sonnet-5-5", "unclear", 2_500_000, -1, 3*time.Hour)
	if _, err := f.db.Exec(`INSERT INTO ai_spend_ledger (agent, task, provider, model, class, state, reserved_micro, price_date, price_rev, created_at, app_month)
		VALUES ('coach', 'chat', 'openai', 'gpt-6.1-sol', 'normal', 'reserved', 2500000, '2026-12-13', 2, ?, '2026-12')`,
		clock.FormatInstant(spendNow.Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE ai_spend_ledger SET state = 'unclear', settled_at = ? WHERE provider = 'openai'`, clock.FormatInstant(spendNow.Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	page := f.settings(t)
	wantAll(t, page,
		fmt.Sprintf("#%d · 2026-12-13 07:00 · Anthropic · Coach · claude-sonnet-5-5 · held US$2.50", a),
		"2026-12-13 08:00 · OpenAI · Coach · gpt-6.1-sol · held US$2.50",
		"the OpenAI usage page for OpenAI rows", "the Anthropic Console for Anthropic rows")
}

func TestSettingsSpendNamesAPricedAlternative(t *testing.T) {
	f := newSpendFixture(t)
	f.h.AIEnvManaged = true
	f.h.Coach = healthcoach.NewAnthropic("sk-test-FAKE", "claude-unpriced-test", spendmeter.Unwired)
	f.h.AIEnvChatModel = "claude-unpriced-test"
	wantAll(t, f.settings(t), "No verified price for claude-unpriced-test", "Choose claude-sonnet-5-5 instead.")
}
