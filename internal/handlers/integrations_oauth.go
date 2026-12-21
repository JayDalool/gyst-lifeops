package handlers

import (
	"errors"
	"net/http"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
	"lifeops-tracker/internal/services"
)

// Settings > Integrations: the OAuth client pair of a grant (GYST-290, ADR 0017
// section 2b). POST /settings/integrations/client saves it, and
// /settings/integrations/client/remove removes it. The fields are write-only:
// the secret goes once into a sealbox.Secret, is never echoed, and an error
// re-renders the card with empty fields and a fixed text. Both routes need the
// GYST password on that request, with the same throttle, same-origin check and
// body limit as the revoke route, and are refused on the public address and
// while sign-in is disabled (a client secret is never entered without a
// password check).

const (
	integMsgClientSaved   = "Client saved. Connect it from this card once the connect step is available."
	integMsgClientRemoved = "Client removed."
	integMsgClientPublic  = "Client details can only be changed on the private address."
	integMsgClientNoAuth  = "Client details can't be changed while sign-in is switched off."
	integMsgClientFailed  = "The client couldn't be saved. Nothing was changed."
)

func (h *Handler) clientAudit(r *http.Request, grant, action, outcome, detail string) {
	ingress, _, _ := loginClient(r)
	if err := h.Service.RecordAudit(r.Context(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, Action: action, TargetRef: "credential:" + services.ClientGate(grant),
		Outcome: outcome, Detail: detail, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

func (h *Handler) integrationsClientPost(w http.ResponseWriter, r *http.Request, remove bool) {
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
	// Take the secret out of the parsed form at once, so no later code path
	// (a re-render, a log of the form) can reach it.
	clientID := r.PostForm.Get("client_id")
	secret := sealbox.NewSecret([]byte(r.PostForm.Get("client_secret")))
	defer secret.Wipe()
	r.PostForm.Del("client_secret")
	r.Form.Del("client_secret")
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
		h.renderSettings(w, r, http.StatusForbidden, aiForm{IntegrationsError: integMsgClientPublic})
		return
	}
	grant := r.PostForm.Get("integration")
	if !isOAuthGrantName(grant) {
		h.renderSettings(w, r, http.StatusBadRequest, aiForm{IntegrationsError: integMsgUnknown})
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

	if remove {
		if err := h.Service.RemoveClient(r.Context(), grant); err != nil {
			h.clientAudit(r, grant, services.AuditActionCredentialRevoked, services.AuditOutcomeFailed, "client_remove_failed")
			h.renderSettings(w, r, http.StatusInternalServerError, aiForm{IntegrationsError: integMsgClientFailed})
			return
		}
		h.clientAudit(r, grant, services.AuditActionCredentialRevoked, services.AuditOutcomeSuccess, "client_removed")
		http.Redirect(w, r, "/settings?integrations=client_removed#integrations", http.StatusSeeOther)
		return
	}
	if err := h.Service.SaveClient(r.Context(), grant, clientID, secret); err != nil {
		h.clientAudit(r, grant, services.AuditActionCredentialDenied, services.AuditOutcomeFailed, "client_save_failed")
		status, text := http.StatusInternalServerError, integMsgClientFailed
		if message, ok := services.UserMessage(err); ok {
			status, text = http.StatusBadRequest, message
		}
		h.renderSettings(w, r, status, aiForm{IntegrationsError: text})
		return
	}
	h.clientAudit(r, grant, services.AuditActionCredentialCreated, services.AuditOutcomeSuccess, "client_saved")
	http.Redirect(w, r, "/settings?integrations=client_saved#integrations", http.StatusSeeOther)
}

func isOAuthGrantName(name string) bool {
	for _, g := range services.OAuthGrants {
		if g == name {
			return true
		}
	}
	return false
}
