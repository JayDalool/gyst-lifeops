package handlers

import (
	"errors"
	"net/http"
	"net/url"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// Settings > Integrations: connect an account, the provider's return, and the
// connection test (GYST-291, ADR 0017 sections 3 and 5). Child C1a of GYST-277;
// integrations_oauth.go (the client pair) belongs to GYST-290.
//
// Nothing here names an account except by its label (main, second, company).
// The redirect after a callback carries one fixed code, never a message, an
// address, the code or the state; the request log keeps routeLabel only.

const (
	integMsgConnected   = "Connected."
	integMsgConnectOff  = "Connect isn't set up on this server yet."
	integMsgConnectGate = "Switch this integration on and save its client first."
	integMsgConnectFail = "That account couldn't be connected. Nothing was changed."
	integMsgTestSoon    = "Wait a few seconds before testing again."
	integMsgTestPublic  = "The connection test is only allowed on the private address."
)

// connectNotices maps the fixed codes of a refused callback to page text. A
// code not in the map shows the generic text.
var connectNotices = map[string]string{
	services.CodeDenied:           "The sign-in was cancelled. Nothing was changed.",
	services.CodeStateInvalid:     "That sign-in link expired or was already used. Start again.",
	services.CodeScopeMismatch:    "Not every permission was granted, so nothing was saved. Start again and allow all of them.",
	services.CodeScopeUnreported:  "Zoho didn't say which permissions it gave, so nothing was saved. Start again.",
	services.CodeTokenIncomplete:  "The provider's answer was incomplete, so nothing was saved. Start again.",
	services.CodeDuplicate:        "That account is already connected here. Nothing was changed.",
	services.CodeMatchUnavailable: "A saved check value for this integration is missing, so nothing was changed. Disconnect its accounts first.",
	services.CodeExchangeFailed:   integMsgConnectFail,
	services.CodeProbeFailed:      integMsgConnectFail,
	services.CodeStoreFailed:      integMsgConnectFail,
	services.CodeGateOff:          integMsgConnectGate,
	services.CodeNotConfigured:    integMsgConnectOff,
}

// testNotices are the fixed words of a connection test.
var testNotices = map[string]string{
	"ok":            "Connection works.",
	"reconnect":     "The provider refused the saved sign-in. Connect again.",
	"scope_missing": "A permission is missing. Connect again and allow all of them.",
	"unreachable":   "The provider couldn't be reached.",
}

func connectNotice(marker string) string {
	if marker == "connected" {
		return integMsgConnected
	}
	if code, ok := cutPrefix(marker, "connect_"); ok {
		if text, ok := connectNotices[code]; ok {
			return text
		}
		return integMsgConnectFail
	}
	if word, ok := cutPrefix(marker, "test_"); ok {
		return testNotices[word]
	}
	return ""
}

func cutPrefix(s, prefix string) (string, bool) {
	if len(s) > len(prefix) && s[:len(prefix)] == prefix {
		return s[len(prefix):], true
	}
	return "", false
}

func (h *Handler) connectActor(r *http.Request) repository.AuditEvent {
	ingress, _, _ := loginClient(r)
	return repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, RequestID: requestIDFrom(r.Context()),
	}
}

// integrationsConnectPost is POST /settings/integrations/connect (the
// password is required, then 303 to the provider's consent page) and
// /settings/integrations/test (no password; one per grant per 10 s).
func (h *Handler) integrationsConnectPost(w http.ResponseWriter, r *http.Request, test bool) {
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
	if h.AuthDisabled {
		h.renderSettings(w, r, http.StatusForbidden, aiForm{IntegrationsError: integMsgClientNoAuth})
		return
	}
	ingress, key, client := loginClient(r)
	if ingress == bucketPublic {
		msg := integMsgClientPublic
		if test {
			msg = integMsgTestPublic
		}
		h.renderSettings(w, r, http.StatusForbidden, aiForm{IntegrationsError: msg})
		return
	}
	grant, label := r.PostForm.Get("integration"), r.PostForm.Get("label")
	if !isOAuthGrantName(grant) {
		h.renderSettings(w, r, http.StatusBadRequest, aiForm{IntegrationsError: integMsgUnknown})
		return
	}
	if h.OAuth == nil {
		h.renderSettings(w, r, http.StatusServiceUnavailable, aiForm{IntegrationsError: integMsgConnectOff})
		return
	}
	if test {
		outcome, err := h.OAuth.TestAccount(r.Context(), grant, label, h.connectActor(r))
		var oe *services.OAuthError
		switch {
		case errors.Is(err, services.ErrTestTooSoon):
			h.renderSettings(w, r, http.StatusTooManyRequests, aiForm{IntegrationsError: integMsgTestSoon})
		case errors.As(err, &oe):
			h.renderSettings(w, r, http.StatusBadRequest, aiForm{IntegrationsError: integMsgUnknown})
		case err != nil:
			h.renderSettings(w, r, http.StatusInternalServerError, aiForm{IntegrationsError: integMsgConnectFail})
		default:
			http.Redirect(w, r, "/settings?integrations=test_"+outcome+"#integrations", http.StatusSeeOther)
		}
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
	to, err := h.OAuth.Start(r.Context(), services.StartInput{
		Grant: grant, Label: label, SessionHash: services.SessionBinding(sessionToken(r)), Actor: h.connectActor(r),
	})
	if err != nil {
		var oe *services.OAuthError
		status, text := http.StatusInternalServerError, integMsgConnectFail
		if errors.As(err, &oe) {
			status = http.StatusConflict
			if oe.Code == services.CodeBadAccount {
				status, text = http.StatusBadRequest, integMsgUnknown
			} else if t, ok := connectNotices[oe.Code]; ok {
				text = t
			}
		}
		h.renderSettings(w, r, status, aiForm{IntegrationsError: text})
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// oauthCallback is GET /integrations/{google|zoho}/callback. It answers 404
// unless the request came in on the tailnet host (the provider returns the
// browser to the tailnet origin, never the public one). The session is the
// middleware's; there is no same-origin check, since the provider is the
// referrer. Every outcome is a 303 back to Settings with one fixed code.
func (h *Handler) oauthCallback(w http.ResponseWriter, r *http.Request, family string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		methodNotAllowed(w)
		return
	}
	if classifyIngress(r) != bucketTailnet || h.OAuth == nil || h.Service == nil || h.Service.Gate == nil {
		notFound(w, r)
		return
	}
	q := r.URL.Query()
	res, err := h.OAuth.Callback(r.Context(), services.CallbackInput{
		Family: family, State: q.Get("state"), Code: q.Get("code"), ProviderError: q.Get("error"),
		AccountsServer: q.Get("accounts-server"), SessionHash: services.SessionBinding(sessionToken(r)), Actor: h.connectActor(r),
	})
	marker := "connected"
	if err != nil {
		marker = "connect_" + services.CodeExchangeFailed
		var oe *services.OAuthError
		if errors.As(err, &oe) {
			marker = "connect_" + url.QueryEscape(oe.Code)
		}
	}
	_ = res
	http.Redirect(w, r, "/settings?integrations="+marker+"#integrations", http.StatusSeeOther)
}
