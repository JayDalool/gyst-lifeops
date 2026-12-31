package handlers

import (
	"context"
	"errors"
	"net/http"

	"lifeops-tracker/internal/assistant"
	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/spendmeter"
)

// Settings → AI provider (GYST-169, Issue #218). The API key is write-only:
// no template, response or log line carries it. Saving or removing it needs
// the GYST password again (step-up, 09 §B.7) because the key spends money.

const (
	aiBodyLimit = 16 << 10

	aiMsgEnvManaged = "The server environment configures the AI provider, so these settings are off."
	aiMsgPassword   = "Incorrect password. Nothing was changed."
	aiMsgNotice     = "AI settings saved."
	aiMsgRemoved    = "API key removed."
)

// aiSettingsData is what settings.html shows for the AI provider section.
type aiSettingsData struct {
	EnvManaged bool
	services.AISettingsView
	Notice string
	Error  string
}

// aiForm carries the values to redraw after a refused submit, plus the
// message. It never has a key or a password; FeedLinks is set only on the one
// answer that made the feed links (GYST-220).
type aiForm struct {
	Provider, ChatModel, PhotoModel string
	Notice, Error                   string
	// SpendNotice and SpendError belong to the AI spending card.
	SpendNotice, SpendError string
	// SecretaryNotice and SecretaryError belong to the Secretary switch.
	SecretaryNotice, SecretaryError string
	// IntegrationsNotice and IntegrationsError belong to the Integrations card.
	IntegrationsNotice, IntegrationsError string
	// FeedNotice, FeedError and FeedLinks belong to the Calendar feed card.
	FeedNotice, FeedError string
	FeedLinks             *calendarFeedLinks
}

// aiNotice maps the ?ai= redirect marker to fixed text; anything else is "".
func aiNotice(marker string) string {
	switch marker {
	case "saved":
		return aiMsgNotice
	case "removed":
		return aiMsgRemoved
	}
	return ""
}

// coach resolves the Health Coach provider for this request. The environment
// takes precedence; otherwise the saved settings are read each time, so a
// save or remove takes effect without a restart. Nil means not configured.
func (h *Handler) coach() healthcoach.Provider {
	if h.Coach != nil || h.AIEnvManaged || h.Service == nil {
		return h.Coach
	}
	meter := h.Meter
	if meter == nil {
		meter = spendmeter.Unwired
	}
	cfg, ok := h.Service.AIEffective()
	if !ok {
		return nil
	}
	h.coachMu.Lock()
	defer h.coachMu.Unlock()
	if h.coachBuilt != nil && h.coachCfg == cfg {
		return h.coachBuilt
	}
	var built healthcoach.Provider
	switch cfg.Provider {
	case services.AIProviderAnthropic:
		built = healthcoach.NewAnthropic(cfg.Key, cfg.ChatModel, meter).WithPhotoModel(cfg.PhotoModel)
	case services.AIProviderOpenAI:
		built = healthcoach.NewOpenAI(cfg.Key, cfg.ChatModel, meter).WithVisionModel(cfg.PhotoModel)
	default:
		return nil
	}
	h.coachCfg, h.coachBuilt = cfg, built
	return built
}

// secretaryProvider resolves the Secretary's provider for this request. The key
// is the environment's Anthropic key while the environment manages AI (even when
// an OpenAI key is also set, and whatever HEALTH_AI_PROVIDER says); otherwise the
// saved key, but only when the saved provider is Anthropic. Anything else is nil:
// "not set up yet" and no call. The model is fixed, whatever the saved or
// environment chat model says, and there is no fallback model or beta.
func (h *Handler) secretaryProvider() assistant.Provider {
	if h.SecretaryProvider != nil {
		return h.SecretaryProvider
	}
	key := ""
	if h.AIEnvManaged {
		key = h.AIEnvAnthropicKey
	} else if h.Service != nil {
		if cfg, ok := h.Service.AIEffective(); ok && cfg.Provider == services.AIProviderAnthropic {
			key = cfg.Key
		}
	}
	if key == "" {
		return nil
	}
	h.secretaryMu.Lock()
	defer h.secretaryMu.Unlock()
	if h.secretaryBuilt != nil && h.secretaryKey == key {
		return h.secretaryBuilt
	}
	meter := h.Meter
	if meter == nil {
		meter = spendmeter.Unwired
	}
	built := h.newSecretaryProvider(key, meter)
	h.secretaryKey, h.secretaryBuilt = key, built
	return built
}

func (h *Handler) renderSettings(w http.ResponseWriter, r *http.Request, status int, form aiForm) {
	// GYST-220: only on or off is read; there is no stored token to show.
	feedOn, err := h.Service.CalendarFeedOn()
	if err != nil {
		serverError(w, err)
		return
	}
	prayer, err := h.Service.PrayerConfig()
	if err != nil {
		serverError(w, err)
		return
	}
	view, err := h.Service.AISettings()
	if err != nil {
		serverError(w, err)
		return
	}
	if form.Provider != "" {
		view.Provider, view.ChatModel, view.PhotoModel = form.Provider, form.ChatModel, form.PhotoModel
	}
	ai := aiSettingsData{EnvManaged: h.AIEnvManaged, AISettingsView: view, Notice: form.Notice, Error: form.Error}
	spend := h.spendCard(r.Context(), ai, form.SpendNotice, form.SpendError)
	if status != http.StatusOK {
		w.WriteHeader(status)
	}
	card, err := h.secretaryCard(form.SecretaryNotice, form.SecretaryError)
	if err != nil {
		serverError(w, err)
		return
	}
	h.render(w, "settings.html", SettingsData{Page: "settings", CalendarFeed: calendarFeedView{On: feedOn, Links: form.FeedLinks, Notice: form.FeedNotice, Error: form.FeedError}, Prayer: prayer, AI: ai, Spend: spend, Secretary: card, Integrations: h.integrationsCard(r, form.IntegrationsNotice, form.IntegrationsError), Backup: h.backupView(), Jobs: h.jobsRowFor(r.Context())})
}

// aiAudit writes one settings.ai_key.* row. It has no detail, and a failure
// is logged by action and request id only.
func (h *Handler) aiAudit(r *http.Request, action, outcome string) {
	ingress, _, _ := loginClient(r)
	if err := h.Service.RecordAudit(r.Context(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, Action: action, TargetRef: "settings:ai",
		Outcome: outcome, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

func (h *Handler) aiSettingsPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return
	}
	if requireSameOrigin(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, aiBodyLimit)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	form := aiForm{
		Provider:   r.PostForm.Get("provider"),
		ChatModel:  r.PostForm.Get("chat_model"),
		PhotoModel: r.PostForm.Get("photo_model"),
	}
	if h.AIEnvManaged {
		form.Error = aiMsgEnvManaged
		h.renderSettings(w, r, http.StatusConflict, aiForm{Error: form.Error})
		return
	}

	// Step-up. The login throttle counts these attempts too, so this form
	// can't be used to guess the password faster than the login page allows.
	ingress, key, client := loginClient(r)
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		h.renderSettings(w, r, http.StatusTooManyRequests, aiForm{Error: throttledMessage})
		return
	}
	defer attempt.Release()
	if err := h.Auth.VerifyPassword(r.PostForm.Get("password")); err != nil {
		if !errors.Is(err, services.ErrInvalidCredentials) {
			serverError(w, err)
			return
		}
		attempt.Fail()
		h.aiAudit(r, services.AuditActionReauthFailed, services.AuditOutcomeFailed)
		form.Error = aiMsgPassword
		h.renderSettings(w, r, http.StatusUnauthorized, form)
		return
	}
	attempt.Succeed()

	action, marker, auditAction := r.PostForm.Get("action"), "saved", services.AuditActionAIKeySet
	var err error
	switch action {
	case "save":
		err = h.Service.SaveAISettings(services.AISettingsInput{
			Provider: form.Provider, ChatModel: form.ChatModel, PhotoModel: form.PhotoModel,
			APIKey: r.PostForm.Get("api_key"),
		})
	case "remove":
		marker, auditAction = "removed", services.AuditActionAIKeyRemove
		// A question already running with this key must not finish with it
		// (GYST-201 K2b, c3): cancel its requests, then drop the key from
		// the handler's caches, then remove it.
		saved, _ := h.Service.AISettings()
		err = h.Service.RemoveAIKey()
		if err == nil && h.Service.Gate != nil && saved.KeySaved {
			h.Service.Gate.CancelRunning(saved.Provider)
		}
		h.clearAICaches()
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if err != nil {
		h.aiAudit(r, auditAction, services.AuditOutcomeFailed)
		if message, ok := services.UserMessage(err); ok {
			form.Error = message
			h.renderSettings(w, r, http.StatusBadRequest, form)
			return
		}
		serverError(w, err)
		return
	}
	h.aiAudit(r, auditAction, services.AuditOutcomeSuccess)
	http.Redirect(w, r, "/settings?ai="+marker+"#ai", http.StatusSeeOther)
}

// newSecretaryProvider is the one place the Secretary's provider is built, for
// the live app and for the tests, so a test of its protections tests the real
// wiring. The last option is the S16 refusal hook of GYST-269: a propose tool
// input the content check stops writes its one approval.refuse row.
func (h *Handler) newSecretaryProvider(key string, meter http.RoundTripper) *healthcoach.Anthropic {
	return healthcoach.NewAnthropic(key, healthcoach.DefaultAnthropicModel, meter).
		WithSpendLabel(healthcoach.SecretaryLabel).
		WithoutFallback().
		WithContentCheck(assistant.ContentCheck).
		WithSendBoundary(assistant.SendBoundary).
		WithRefusedToolInput(func(ctx context.Context, tool string) { h.Assistant.RefusedToolInput(ctx, tool) })
}
