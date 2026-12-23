package handlers

import (
	"errors"
	"net/http"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// Settings > Integrations (GYST-201 K3). Lists each integration with a fixed
// state word and lets the owner switch one off (Revoke) or on again. Neither
// action can be done without the GYST password on that request, with the same
// sign-in throttle, same-origin check and body limit as /settings/ai. The page
// never shows a token, a key id, an address or a scope string.

const (
	integMsgPassword   = "Incorrect password. Nothing was changed."
	integMsgRevoked    = "Switched off. Requests of that integration are stopped."
	integMsgOn         = "Switched on. Connect it again if it needs a new sign-in."
	integMsgUnfinished = "Switched off, but not everything could be saved yet. It is trying again; access stays off."
	integMsgKeysLeft   = "It can't be switched on yet: a key file is still on disk. Nothing was changed."
	integMsgPublic     = "Switching on is only allowed on the private address."
	integMsgUnknown    = "Unknown integration."
	integMsgSendPublic = "Allowing sends is only possible on the private address."
	integMsgSendNo     = "Connect the company mailbox first. Nothing was changed."
	integMsgSendAsk    = "Sending from the company mailbox is set to ask every time."
	integMsgSendOff    = "Sending from the company mailbox is off."
)

var integrationLabels = map[string]string{
	services.IntegrationHevy: "Hevy", services.IntegrationGitHub: "GitHub",
	services.IntegrationJira: "Jira", services.IntegrationSlack: "Slack",
	services.IntegrationAnthropic: "Anthropic (AI)", services.IntegrationOpenAI: "OpenAI (AI)",
	services.IntegrationGoogleCalendar: "Google Calendar", services.IntegrationGoogleMail: "Google Mail",
	services.IntegrationZohoMail: "Zoho Mail",
}

type integrationRow struct {
	Name      string // form value
	Label     string
	State     string // "set", "unset", "off", "unfinished", "unreadable"
	StateText string
	CanRevoke bool
	CanTurnOn bool
	// Grant is set on the OAuth grants, which also show their client pair.
	Grant  bool
	Client clientRow
	// Accounts and the Connect button (GYST-291). Labels and fixed state words
	// only: no address, ref, scope or time of a token is ever on the card.
	Accounts     []accountRow
	ConnectLabel string // the label the Connect button starts; "" hides it
	ConnectText  string
	// SendShown puts the company mailbox's send permission on the card (Zoho
	// only, while the company account is connected); SendAsk is its state.
	SendShown, SendAsk bool
}

type accountRow struct {
	Label     string
	State     string // connected, reconnect, unreachable, not_connected
	StateText string
}

var accountStateText = map[string]string{
	"connected": "Connected", "reconnect": "Reconnect needed", "unreachable": "Provider unreachable", "not_connected": "Not connected",
}

// clientRow is the whole of what the card knows about a client pair: that it is
// saved, the day, and at most the last 4 characters of the (public) client ID.
type clientRow struct {
	Saved   bool
	SavedOn string // YYYY-MM-DD
	IDLast4 string
}

type integrationsCard struct {
	Rows          []integrationRow
	Notice, Error string
}

func (h *Handler) integrationConfigured(name string) bool {
	if h.Service == nil {
		return false
	}
	switch name {
	case services.IntegrationHevy:
		return h.Service.Training != nil && h.Service.Training.Provider != nil
	case services.IntegrationGitHub:
		return h.Service.ProviderCreds.GitHubToken != ""
	case services.IntegrationJira:
		return h.Service.ProviderCreds.JiraToken != ""
	case services.IntegrationSlack:
		return h.Service.ProviderCreds.SlackToken != ""
	case services.IntegrationAnthropic, services.IntegrationOpenAI:
		if h.AIEnvManaged {
			if name == services.IntegrationAnthropic {
				return h.AIEnvAnthropicKey != ""
			}
			return h.Coach != nil && h.AIEnvAnthropicKey == ""
		}
		cfg, ok := h.Service.AIEffective()
		return ok && cfg.Provider == name
	}
	return false
}

func (h *Handler) integrationsCard(r *http.Request, notice, errText string) integrationsCard {
	card := integrationsCard{Notice: notice, Error: errText}
	if h.Service == nil || h.Service.Gate == nil {
		return card
	}
	for _, st := range h.Service.Gate.States(r.Context()) {
		label, ok := integrationLabels[st.Name]
		if !ok {
			continue
		}
		row := integrationRow{Name: st.Name, Label: label}
		switch {
		case st.Pending:
			row.State, row.StateText = "unfinished", "Switched off, not finished (trying again)"
			row.CanTurnOn = false
		case st.Gate != "on":
			row.State, row.StateText = "off", "Switched off"
			row.CanTurnOn = true
		case h.integrationConfigured(st.Name):
			row.State, row.StateText = "set", "Set on the server"
			row.CanRevoke = true
		default:
			row.State, row.StateText = "unset", "Not set"
			row.CanRevoke = true
		}
		if isOAuthGrantName(st.Name) {
			row.Grant = true
			if pair := h.Service.ClientState(r.Context(), st.Name); pair.Saved {
				row.Client = clientRow{Saved: true, IDLast4: pair.IDLast4}
				if len(pair.SavedAt) >= 10 {
					row.Client.SavedOn = pair.SavedAt[:10]
				}
			}
			h.fillAccounts(r, &row, st.Gate == "on")
			// The header follows the main account when no server key sets it;
			// switched-off and unfinished states keep priority (GYST-336).
			if row.State == "unset" {
				for _, a := range row.Accounts {
					if a.State == "connected" {
						row.State, row.StateText = "connected", "Connected"
						break
					}
				}
			}
		}
		card.Rows = append(card.Rows, row)
	}
	return card
}

// fillAccounts adds the grant's accounts and its Connect button. C1a offers the
// grant's first label (main, or company on Zoho); the picker for the others is
// GYST-291 C1b.
func (h *Handler) fillAccounts(r *http.Request, row *integrationRow, gateOn bool) {
	if h.OAuth == nil || h.OAuth.BaseURL == "" {
		return
	}
	for _, a := range h.OAuth.AccountStates(r.Context(), row.Name) {
		row.Accounts = append(row.Accounts, accountRow{Label: a.Label, State: a.State, StateText: accountText(a)})
		if row.Name == services.IntegrationZohoMail && a.Label == services.LabelCompany && a.State == "connected" {
			row.SendShown, row.SendAsk = true, a.WriteMode == "ask"
		}
	}
	p, ok := h.OAuth.Providers[row.Name]
	if !ok || !gateOn || !row.Client.Saved {
		return
	}
	row.ConnectLabel = p.Labels[0]
	row.ConnectText = "Connect " + row.ConnectLabel
	for _, a := range row.Accounts {
		if a.Label == row.ConnectLabel {
			row.ConnectText = "Connect " + row.ConnectLabel + " again"
		}
	}
}

// accountText is fixed words only. A Zoho connect whose token answer left the
// scope field out says so; no provider text is ever shown.
func accountText(a services.AccountState) string {
	if a.ScopeMissing {
		return "A permission is missing. Connect again and allow all of them."
	}
	if a.ScopeUnreported {
		return "Connected. Zoho did not list the permissions it gave."
	}
	return accountStateText[a.State]
}

func integrationsNotice(marker string) string {
	if t := connectNotice(marker); t != "" {
		return t
	}
	switch marker {
	case "revoked":
		return integMsgRevoked
	case "on":
		return integMsgOn
	case "unfinished":
		return integMsgUnfinished
	case "client_saved":
		return integMsgClientSaved
	case "client_removed":
		return integMsgClientRemoved
	case "send_ask":
		return integMsgSendAsk
	case "send_off":
		return integMsgSendOff
	}
	return ""
}

func (h *Handler) integrationsAudit(r *http.Request, action, outcome string) {
	ingress, _, _ := loginClient(r)
	if err := h.Service.RecordAudit(r.Context(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, Action: action, TargetRef: "settings:integrations",
		Outcome: outcome, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

// integrationsPost is POST /settings/integrations/revoke and /on.
func (h *Handler) integrationsPost(w http.ResponseWriter, r *http.Request, turnOn bool) {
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
	if h.Service == nil || h.Service.Gate == nil {
		notFound(w, r)
		return
	}
	name := r.PostForm.Get("integration")
	if _, ok := integrationLabels[name]; !ok {
		h.renderSettings(w, r, http.StatusBadRequest, aiForm{IntegrationsError: integMsgUnknown})
		return
	}
	ingress, key, client := loginClient(r)
	// 10A D-S1: turning on is refused on the public address. Revoke is
	// allowed everywhere.
	if turnOn && ingress == bucketPublic {
		h.renderSettings(w, r, http.StatusForbidden, aiForm{IntegrationsError: integMsgPublic})
		return
	}
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		h.renderSettings(w, r, http.StatusTooManyRequests, aiForm{IntegrationsError: throttledMessage})
		return
	}
	defer attempt.Release()
	if err := h.Auth.VerifyPassword(r.PostForm.Get("password")); err != nil {
		if !errors.Is(err, services.ErrInvalidCredentials) {
			serverError(w, err)
			return
		}
		attempt.Fail()
		h.integrationsAudit(r, services.AuditActionReauthFailed, services.AuditOutcomeFailed)
		h.renderSettings(w, r, http.StatusUnauthorized, aiForm{IntegrationsError: integMsgPassword})
		return
	}
	attempt.Succeed()

	actor := repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, RequestID: requestIDFrom(r.Context()),
	}
	if turnOn {
		err := h.Service.Gate.TurnOnAs(r.Context(), name, actor)
		switch {
		case errors.Is(err, services.ErrKeysLeft):
			h.renderSettings(w, r, http.StatusConflict, aiForm{IntegrationsError: integMsgKeysLeft})
			return
		case err != nil:
			h.integrationsAudit(r, services.AuditActionCredentialDenied, services.AuditOutcomeFailed)
			h.renderSettings(w, r, http.StatusInternalServerError, aiForm{IntegrationsError: integMsgUnfinished})
			return
		}
		http.Redirect(w, r, "/settings?integrations=on#integrations", http.StatusSeeOther)
		return
	}
	_, err := h.Service.Gate.RevokeAs(r.Context(), name, actor)
	if name == services.IntegrationAnthropic || name == services.IntegrationOpenAI {
		h.clearAICaches()
	}
	if errors.Is(err, services.ErrRevokeUnfinished) {
		// Access is already off; the page says what is not saved yet.
		http.Redirect(w, r, "/settings?integrations=unfinished#integrations", http.StatusSeeOther)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/settings?integrations=revoked#integrations", http.StatusSeeOther)
}

// clearAICaches drops the Coach and Secretary providers built from a key, so a
// revoked or removed key is not held by the handler (GYST-201 K2b).
func (h *Handler) clearAICaches() {
	h.coachMu.Lock()
	h.coachCfg, h.coachBuilt = services.AIConfig{}, nil
	h.coachMu.Unlock()
	h.secretaryMu.Lock()
	h.secretaryKey, h.secretaryBuilt = "", nil
	h.secretaryMu.Unlock()
}

// integrationsWritePost is POST /settings/integrations/write (GYST-325): the
// company mailbox's send permission, "off" or "ask every time". Only the Zoho
// company account has one. It has Revoke's guards (same origin, throttle, the
// GYST password on that request) and, like Turn on, "ask" is refused on the
// public address (10A D-S1). "off" works everywhere. One audit row with fixed
// words; the grant row is never touched.
func (h *Handler) integrationsWritePost(w http.ResponseWriter, r *http.Request) {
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
	if h.Service == nil || h.Service.Gate == nil || h.OAuth == nil {
		notFound(w, r)
		return
	}
	mode := r.PostForm.Get("mode")
	if r.PostForm.Get("integration") != services.IntegrationZohoMail || r.PostForm.Get("label") != services.LabelCompany ||
		(mode != "off" && mode != "ask") {
		h.renderSettings(w, r, http.StatusBadRequest, aiForm{IntegrationsError: integMsgUnknown})
		return
	}
	ingress, key, client := loginClient(r)
	if mode == "ask" && ingress == bucketPublic {
		h.renderSettings(w, r, http.StatusForbidden, aiForm{IntegrationsError: integMsgSendPublic})
		return
	}
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		h.renderSettings(w, r, http.StatusTooManyRequests, aiForm{IntegrationsError: throttledMessage})
		return
	}
	defer attempt.Release()
	if err := h.Auth.VerifyPassword(r.PostForm.Get("password")); err != nil {
		if !errors.Is(err, services.ErrInvalidCredentials) {
			serverError(w, err)
			return
		}
		attempt.Fail()
		h.integrationsAudit(r, services.AuditActionReauthFailed, services.AuditOutcomeFailed)
		h.renderSettings(w, r, http.StatusUnauthorized, aiForm{IntegrationsError: integMsgPassword})
		return
	}
	attempt.Succeed()
	actor := repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, RequestID: requestIDFrom(r.Context()),
	}
	changed, err := h.Service.SetCompanySendMode(r.Context(), h.OAuth, mode, actor)
	switch {
	case errors.Is(err, services.ErrSendModeNoAccount):
		h.renderSettings(w, r, http.StatusConflict, aiForm{IntegrationsError: integMsgSendNo})
		return
	case err != nil || !changed:
		h.renderSettings(w, r, http.StatusInternalServerError, aiForm{IntegrationsError: integMsgUnfinished})
		return
	}
	http.Redirect(w, r, "/settings?integrations=send_"+mode+"#integrations", http.StatusSeeOther)
}
