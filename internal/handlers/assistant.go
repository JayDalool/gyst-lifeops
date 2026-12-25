package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/services"
)

// The Secretary (GYST-256, Issue #349): chat only. GET and POST /assistant and
// POST /assistant/clear, plus the switch in Settings. The turn itself is in
// internal/assistant; this file is the page, the provider and the switch.

// secretaryOn reads the switch. A missing row, an error or no store is off.
func (h *Handler) secretaryOn() bool {
	if h.Service == nil || h.Service.Repo == nil {
		return false
	}
	on, err := h.Service.Repo.SecretaryEnabled()
	return err == nil && on
}

// secretaryReady is the switch on and a key present.
func (h *Handler) secretaryReady() bool {
	return h.secretaryOn() && h.secretaryProvider() != nil
}

type assistantPageData struct {
	Page string
	// State is "ready", "off" or "notset".
	State        string
	Turns        []assistant.ViewTurn
	Question     string
	Error        string
	SpendWarning string
	Prompts      []string
}

var assistantPrompts = []string{
	"What is due today?",
	"When is the next prayer?",
	"Which projects have I neglected?",
	"How has my training been this week?",
}

func (h *Handler) renderAssistant(w http.ResponseWriter, r *http.Request, status int, question, errText string) {
	data := assistantPageData{Page: "assistant", State: "ready", Question: question, Error: errText, Prompts: assistantPrompts}
	switch {
	case !h.secretaryOn():
		data.State = "off"
	case h.secretaryProvider() == nil:
		data.State = "notset"
	}
	if data.State == "ready" {
		data.SpendWarning = h.coachSpendWarning(r.Context())
		turns, err := h.Assistant.View()
		if err != nil {
			serverError(w, err)
			return
		}
		data.Turns = turns
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	h.render(w, "assistant.html", data)
}

func (h *Handler) assistantPage(w http.ResponseWriter, r *http.Request) {
	if !postGuard(w, r, "GET, POST") {
		return
	}
	if r.Method == http.MethodGet {
		h.renderAssistant(w, r, http.StatusOK, "", "")
		return
	}
	question := strings.TrimSpace(r.PostFormValue("q"))
	// GYST-256 review: a question is put back in the form only after the guard
	// has looked at it, on every path, so no early failure (too long, off, busy)
	// can echo a typed key, code or card number.
	shown := ""
	if secretary.CheckText(question) == nil {
		shown = question
	}
	switch {
	case question == "":
		h.renderAssistant(w, r, http.StatusBadRequest, shown, "Type a question first")
		return
	case utf8.RuneCountInString(question) > assistant.MaxQuestion:
		h.renderAssistant(w, r, http.StatusBadRequest, shown, "Questions can be at most "+strconv.Itoa(assistant.MaxQuestion)+" characters")
		return
	}
	// Off and not-set-up are answered here without reading any Health data; Ask
	// checks both again, first thing.
	provider := h.secretaryProvider()
	switch {
	case !h.secretaryOn():
		h.renderAssistant(w, r, http.StatusConflict, shown, assistant.ErrOff.Error())
		return
	case provider == nil:
		h.renderAssistant(w, r, http.StatusServiceUnavailable, shown, assistant.ErrNotSetUp.Error())
		return
	}
	base, ok := h.healthBase(w)
	if !ok {
		return
	}
	// Hevy is wired as a syncer (secretary.New always adds it). The calendar slot
	// has no Sync and the reader only reads the stored copy: a mail or calendar
	// provider read never runs during a turn, so the write list stays as c11 says
	// (the calendar.sync job and its tick do the reading).
	deps := secretary.Deps{Service: h.Service, Health: coachHealth{h: h, data: base, now: h.Service.Now(), loc: h.Service.Location()}, Proposer: h.Assistant.Proposer(), MailPropose: h.Service.MailSender != nil}
	h.wireConnected(r, &deps, question)
	cat, err := secretary.New(deps)
	if err != nil {
		serverError(w, err)
		return
	}
	_, err = h.Assistant.Ask(r.Context(), assistant.Input{Question: question, Provider: provider, Catalogue: cat})
	if err != nil {
		h.assistantRefused(w, r, shown, err)
		return
	}
	http.Redirect(w, r, "/assistant#latest", http.StatusSeeOther)
}

// assistantRefused answers a turn that failed: the status, one log line with the
// category only, and the page with the sentence. It is its own method so a test
// can drive the log call itself (GYST-313).
func (h *Handler) assistantRefused(w http.ResponseWriter, r *http.Request, shown string, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, secretary.ErrOwnWords), errors.Is(err, secretary.ErrWithheld):
		status = http.StatusBadRequest
	case errors.Is(err, assistant.ErrBusy), errors.Is(err, assistant.ErrInFlight), assistant.IsSpendRefusal(err):
		status = http.StatusTooManyRequests
	case errors.Is(err, assistant.ErrOff):
		status = http.StatusConflict
	case errors.Is(err, assistant.ErrNotSetUp):
		status = http.StatusServiceUnavailable
	}
	// Only the fixed sentence is shown, and only its category is logged: the
	// question, the rows and the vendor text are never logged.
	h.log().LogAttrs(r.Context(), slog.LevelWarn, "secretary refused",
		slog.String("event", "secretary.failed"),
		slog.String("category", refusalCategory(err)),
		slog.String("request_id", requestIDFrom(r.Context())))
	h.renderAssistant(w, r, status, shown, err.Error())
}

// refusalCategory is what the "secretary refused" log carries. GYST-313: a
// withheld error also names its source and the guard's kind for the page, but
// logs never carry a kind (secretary doc.go), so only the plain sentence is logged.
func refusalCategory(err error) string {
	if errors.Is(err, secretary.ErrWithheld) {
		return secretary.ErrWithheld.Error()
	}
	return err.Error()
}

func (h *Handler) assistantClear(w http.ResponseWriter, r *http.Request) {
	if !postGuard(w, r, "POST") {
		return
	}
	if err := h.Assistant.Clear(); err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/assistant", http.StatusSeeOther)
}

// ---- the switch in Settings -------------------------------------------------

// secretaryCard is what settings.html shows for the Secretary switch.
type secretaryCard struct {
	On         bool
	KeyReady   bool
	Notice     string
	Error      string
	EnvManaged bool
	// The mail switch (GYST-323). MailShown is false when mail is not wired.
	MailShown, MailOn, MailConnected bool
}

const (
	secretaryMsgOn       = "The Secretary is on."
	secretaryMsgOff      = "The Secretary is off."
	secretaryMsgPassword = "Incorrect password. Nothing was changed."
)

func (h *Handler) secretaryCard(notice, errText string) (secretaryCard, error) {
	on, err := h.Service.Repo.SecretaryEnabled()
	if err != nil {
		return secretaryCard{}, err
	}
	card := secretaryCard{On: on, KeyReady: h.secretaryProvider() != nil, Notice: notice, Error: errText, EnvManaged: h.AIEnvManaged}
	if h.Mail != nil {
		card.MailShown, card.MailOn, card.MailConnected = true, h.Mail.MailSwitch(context.Background()), h.Mail.Connected(context.Background())
	}
	return card, nil
}

// secretaryAudit writes one settings row for a try at the switch. It has no
// detail; a failure is logged by action and request id only.
func (h *Handler) secretaryAudit(r *http.Request, action, outcome string) {
	ingress, _, _ := loginClient(r)
	if err := h.Service.RecordAudit(r.Context(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, Action: action, TargetRef: "settings:secretary",
		Outcome: outcome, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

// switchGuard runs the guards both Settings switches share: POST only, same
// origin, a known action, the login throttle and the GYST password. It answers the
// refusals itself and returns ok false; otherwise the action is "on" or "off".
func (h *Handler) switchGuard(w http.ResponseWriter, r *http.Request, fail func(msg string) aiForm, audit func(action, outcome string)) (action string, ok bool) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return "", false
	}
	if requireSameOrigin(w, r) {
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, aiBodyLimit)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return "", false
	}
	action = r.PostForm.Get("action")
	if action != "on" && action != "off" {
		http.Error(w, "unknown action", http.StatusBadRequest)
		return "", false
	}
	ingress, key, client := loginClient(r)
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		h.renderSettings(w, r, http.StatusTooManyRequests, fail(throttledMessage))
		return "", false
	}
	defer attempt.Release()
	if err := h.Auth.VerifyPassword(r.PostForm.Get("password")); err != nil {
		if !errors.Is(err, services.ErrInvalidCredentials) {
			serverError(w, err)
			return "", false
		}
		attempt.Fail()
		audit(services.AuditActionReauthFailed, services.AuditOutcomeFailed)
		h.renderSettings(w, r, http.StatusUnauthorized, fail(secretaryMsgPassword))
		return "", false
	}
	attempt.Succeed()
	return action, true
}

// secretarySwitchPost is POST /settings/secretary. Same guards as /settings/ai:
// POST only, same origin, the login throttle, the GYST password. Turning on or off
// writes secretary_switch and one audit row, and nothing else (Jay's Q1 option A:
// c11 is about what a question changes). Turning off stops any running question
// before it returns. It works when the environment manages AI.
func (h *Handler) secretarySwitchPost(w http.ResponseWriter, r *http.Request) {
	action, ok := h.switchGuard(w, r,
		func(msg string) aiForm { return aiForm{SecretaryError: msg} },
		func(a, o string) { h.secretaryAudit(r, a, o) })
	if !ok {
		return
	}
	now := h.Service.Now()
	auditAction, marker := services.AuditActionSecretaryOn, "on"
	write := func() error { return h.Service.Repo.SetSecretaryEnabled(true, now) }
	if action == "off" {
		auditAction, marker = services.AuditActionSecretaryOff, "off"
		write = func() error { return h.Service.Repo.SetSecretaryEnabled(false, now) }
	}
	var err error
	if action == "off" {
		err = h.Assistant.Stop(write)
	} else {
		err = write()
	}
	if err != nil {
		h.secretaryAudit(r, auditAction, services.AuditOutcomeFailed)
		serverError(w, err)
		return
	}
	h.secretaryAudit(r, auditAction, services.AuditOutcomeSuccess)
	http.Redirect(w, r, "/settings?secretary="+marker+"#secretary", http.StatusSeeOther)
}

// secretaryMailPost is POST /settings/secretary-mail (GYST-323): the mail switch,
// which is also the owner's standing authorization. Same guards as the Secretary
// switch. Off goes through Assistant.Stop, so a running question ends before the
// stored headers are deleted; the audit row has no detail.
func (h *Handler) secretaryMailPost(w http.ResponseWriter, r *http.Request) {
	if h.Mail == nil {
		notFound(w, r)
		return
	}
	audit := func(a, o string) { h.secretaryMailAudit(r, a, o) }
	action, ok := h.switchGuard(w, r, func(msg string) aiForm { return aiForm{SecretaryError: msg} }, audit)
	if !ok {
		return
	}
	on := action == "on"
	write := func() error { return h.Mail.SetMailSwitch(r.Context(), on) }
	auditAction, marker := services.AuditActionSecretaryMailOn, "mail_on"
	if !on {
		auditAction, marker = services.AuditActionSecretaryMailOff, "mail_off"
	}
	var err error
	if on {
		err = write()
	} else {
		err = h.Assistant.Stop(write)
	}
	if err != nil {
		audit(auditAction, services.AuditOutcomeFailed)
		serverError(w, err)
		return
	}
	audit(auditAction, services.AuditOutcomeSuccess)
	http.Redirect(w, r, "/settings?secretary="+marker+"#secretary", http.StatusSeeOther)
}

// secretaryMailAudit is secretaryAudit for the mail switch: no detail, ever.
func (h *Handler) secretaryMailAudit(r *http.Request, action, outcome string) {
	ingress, _, _ := loginClient(r)
	if err := h.Service.RecordAudit(r.Context(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, Action: action, TargetRef: "settings:secretary_mail",
		Outcome: outcome, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

func secretaryNotice(marker string) string {
	switch marker {
	case "on":
		return secretaryMsgOn
	case "off":
		return secretaryMsgOff
	case "mail_on":
		return "Mail is on. The Secretary can read mail headers when you ask about email."
	case "mail_off":
		return "Mail is off. Stored mail headers were deleted."
	}
	return ""
}

// wireConnected fills the Secretary's calendar reader and accounts list from the
// stored copy and the account rows (GYST-270). Deps.Calendar is set only when the
// grant is on and the main account has a saved credential; otherwise it stays
// nil and the brief says connected:false.
//
// GYST-323: list_mail is wired only when the mail is connected AND the Settings
// mail switch is On AND the question is about email. Otherwise the tool is not in
// the list, so the model cannot call it and no header is read.
func (h *Handler) wireConnected(r *http.Request, deps *secretary.Deps, question string) {
	if h.OAuth != nil && h.Service != nil && h.Service.Gate != nil {
		deps.Accounts = connectedAccounts{h: h}
	}
	if h.Mail != nil && h.Mail.Connected(r.Context()) {
		// GYST-308: the count only. The slot has no Sync, so a turn reads the stored
		// number and never asks Zoho.
		src := storedMail{svc: h.Mail}
		deps.Mail = src
		deps.Syncers = map[string]secretary.Syncer{}
		deps.Syncers[secretary.SourceMail] = secretary.StoredMailSyncer(src, func() bool { return h.Mail.Connected(r.Context()) })
		if h.Mail.MailSwitch(r.Context()) && secretary.MailQuestion(question) {
			deps.MailList = storedMailHeaders{svc: h.Mail}
			deps.MailOn = func() bool { return h.Mail.MailSwitch(r.Context()) }
		}
	}
	if h.Calendar == nil || !h.Calendar.Connected(r.Context()) {
		return
	}
	src := storedCalendar{svc: h.Calendar}
	deps.Calendar = secretary.StoredCalendar(src, h.Service.Location())
	if deps.Syncers == nil {
		deps.Syncers = map[string]secretary.Syncer{}
	}
	deps.Syncers[secretary.SourceCalendar] = secretary.StoredCalendarSyncer(src, func() bool { return h.Calendar.Connected(r.Context()) })
}

// storedMail adapts the Zoho mail sync to secretary.MailSource.
type storedMail struct{ svc MailSource }

func (s storedMail) Unread(ctx context.Context) (secretary.MailUnread, error) {
	c, ok, err := s.svc.Stored(ctx)
	if err != nil {
		return secretary.MailUnread{}, err
	}
	return secretary.MailUnread{Count: c.Unread, More: c.More, At: c.At, Synced: ok}, nil
}

// storedMailHeaders adapts the Zoho mail sync to secretary.MailLister. It is the
// ONE caller of ZohoMailSyncer.StoredHeaders (a guard test pins that): no job,
// brief, export or log path reads the stored headers.
type storedMailHeaders struct{ svc MailSource }

func (s storedMailHeaders) Headers(ctx context.Context, limit int, unreadOnly bool) ([]secretary.MailHeader, time.Time, bool, error) {
	rows, at, ok, err := s.svc.StoredHeaders(ctx, limit, unreadOnly)
	switch {
	case errors.Is(err, services.ErrMailOff), errors.Is(err, services.ErrMailNotConnected):
		return nil, time.Time{}, false, nil
	case err != nil || !ok:
		return nil, time.Time{}, false, err
	}
	out := make([]secretary.MailHeader, 0, len(rows))
	for _, r := range rows {
		out = append(out, secretary.MailHeader{Sender: r.Sender, Subject: r.Subject, Received: r.Received, Unread: r.Unread})
	}
	return out, at, true, nil
}

// storedCalendar adapts the calendar sync to secretary.CalendarSource.
type storedCalendar struct{ svc *services.CalendarSyncer }

func (s storedCalendar) Stored(ctx context.Context, from, to time.Time) ([]secretary.CalendarEvent, time.Time, error) {
	rows, at, err := s.svc.Stored(ctx, from, to)
	if err != nil {
		return nil, time.Time{}, err
	}
	out := make([]secretary.CalendarEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, secretary.CalendarEvent{Start: r.Start, End: r.End, Busy: r.Busy, Title: r.Title})
	}
	return out, at, nil
}

// connectedAccounts adapts AccountStates to secretary.AccountLister: label and
// state word only, "off" for a service whose gate is off.
type connectedAccounts struct{ h *Handler }

func (c connectedAccounts) Accounts(ctx context.Context, service string) ([]secretary.ConnectedAccount, error) {
	off := c.h.Service.Gate.Allowed(ctx, service) != nil
	var out []secretary.ConnectedAccount
	for _, st := range c.h.OAuth.AccountStates(ctx, service) {
		word := st.State
		if off {
			word = secretary.AccountOff
		}
		out = append(out, secretary.ConnectedAccount{Label: st.Label, State: word})
	}
	return out, nil
}
