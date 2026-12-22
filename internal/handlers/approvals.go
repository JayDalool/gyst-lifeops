package handlers

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"lifeops-tracker/internal/approvals"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/secretary"
	"lifeops-tracker/internal/services"
)

// POST /approvals/{id}/confirm and /approvals/{id}/dismiss (GYST-269, ADR 0007).
// This is the boundary: nothing the Secretary proposed exists until a signed-in
// browser session taps Confirm here. Slack, voice and model text have no route.

// newApprovals builds the Confirm engine over the services' own audit writer and
// registers the services' Actions.
func newApprovals(svc *services.Service) *approvals.Service {
	a := &approvals.Service{
		Repo:  svc.Repo,
		Audit: svc,
		// S16 on the stored payload, again at Confirm (nil would fail closed).
		Guard: func(b []byte) error {
			if secretary.Guard(string(b)) {
				return errors.New("guard hit")
			}
			return nil
		},
		Enabled: func(string) bool {
			on, err := svc.Repo.SecretaryEnabled()
			return err == nil && on
		},
		Now:          func() time.Time { return svc.Now() },
		ProcessStart: svc.MailProcessStart,
	}
	for _, act := range svc.SecretaryActions() {
		a.Register(act)
	}
	return a
}

// approvalStatus maps a fixed Service error to its HTTP status.
func approvalStatus(err error) int {
	switch {
	case errors.Is(err, approvals.ErrUnknown):
		return http.StatusNotFound
	case errors.Is(err, approvals.ErrExpired), errors.Is(err, approvals.ErrUsed), errors.Is(err, approvals.ErrChanged), errors.Is(err, approvals.ErrOff):
		return http.StatusConflict
	case errors.Is(err, approvals.ErrWithheld):
		return http.StatusBadRequest
	case errors.Is(err, approvals.ErrNoSession):
		return http.StatusUnauthorized
	case errors.Is(err, approvals.ErrForbiddenKind), errors.Is(err, approvals.ErrStepUp):
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}

const approvalMsgReauth = "That password is not right, so nothing was done."

// approvalPasswordCheck verifies the posted password through the login
// throttle. A wrong one writes the reauth.failed audit row and changes nothing.
// It returns the HTTP status and fixed sentence for a refusal.
func (h *Handler) approvalPasswordCheck(r *http.Request, password string) (ok bool, status int, sentence string) {
	ingress, key, client := loginClient(r)
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		return false, http.StatusTooManyRequests, throttledMessage
	}
	defer attempt.Release()
	if err := h.Auth.VerifyPassword(password); err != nil {
		if errors.Is(err, services.ErrInvalidCredentials) {
			attempt.Fail()
			h.approvalAudit(r, services.AuditActionReauthFailed, services.AuditOutcomeFailed)
			return false, http.StatusUnauthorized, approvalMsgReauth
		}
		return false, http.StatusInternalServerError, approvals.ErrUnavailable.Error()
	}
	attempt.Succeed()
	h.approvalAudit(r, services.AuditActionReauthSucceeded, services.AuditOutcomeSuccess)
	return true, 0, ""
}

func (h *Handler) approvalAudit(r *http.Request, action, outcome string) {
	ingress, _, _ := loginClient(r)
	if err := h.Service.RecordAudit(r.Context(), repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, Action: action, TargetRef: "approval:confirm",
		Outcome: outcome, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

const approvalRefusedAuthOff = "Confirm needs a signed-in session, and sign-in is turned off here, so nothing was done."

func (h *Handler) approvalAction(w http.ResponseWriter, r *http.Request, segments []string) {
	if len(segments) != 3 || (segments[2] != "confirm" && segments[2] != "dismiss" && segments[2] != "cancel") {
		notFound(w, r)
		return
	}
	// GET and every other method: 405, no write, no audit row.
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return
	}
	id, err := strconv.ParseInt(segments[1], 10, 64)
	if err != nil || id <= 0 || h.Approvals == nil {
		notFound(w, r)
		return
	}
	ingress, _, _ := loginClient(r)
	token := sessionToken(r)
	actor := approvals.Actor{Ref: services.SessionActorRef(token), SessionRef: services.SessionActorRef(token), Ingress: ingress, RequestID: requestIDFrom(r.Context())}
	// Same-origin is checked here, by this route itself:
	// this route is the boundary and does not lean on a shared helper. A refusal
	// writes its one audit row (plan test 5).
	if requireSameOrigin(w, r) {
		h.Approvals.Refuse(r.Context(), id, "cross_origin", actor)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	// Authenticated() serves every route with no session when auth is off
	// (middleware.go), so this route checks for itself: auth off refuses, and
	// otherwise the cookie must name a live session right now.
	if h.AuthDisabled {
		h.Approvals.Refuse(r.Context(), id, "auth_disabled", actor)
		h.renderAssistant(w, r, http.StatusForbidden, "", approvalRefusedAuthOff)
		return
	}
	if err := h.Service.ValidateSession(token); err != nil {
		h.Approvals.Refuse(r.Context(), id, "signed_out", actor)
		h.renderAssistant(w, r, http.StatusUnauthorized, "", approvals.ErrNoSession.Error())
		return
	}
	origin := h.Approvals.Origin(r.Context(), id)
	switch segments[2] {
	case "confirm":
		// A step-up kind needs the GYST password checked in this very request,
		// through the login throttle (GYST-322). Only this handler sets the flag; a
		// kind that needs no password never looks at the field.
		if pw := r.PostFormValue("password"); pw != "" {
			ok, status, sentence := h.approvalPasswordCheck(r, pw)
			if !ok {
				h.Approvals.Refuse(r.Context(), id, "reauth_failed", actor)
				h.renderAssistant(w, r, status, "", sentence)
				return
			}
			actor.PasswordChecked = true
		}
		_, err = h.Approvals.Confirm(r.Context(), id, r.PostFormValue("hash"), actor)
	case "cancel":
		err = h.Approvals.Cancel(r.Context(), id, actor)
	default:
		err = h.Approvals.Dismiss(r.Context(), id, actor)
	}
	if err != nil {
		status := approvalStatus(err)
		sentence := err.Error()
		if status == http.StatusInternalServerError {
			sentence = approvals.ErrUnavailable.Error()
		}
		h.log().LogAttrs(r.Context(), slog.LevelWarn, "approval refused",
			slog.String("event", "approval.refused"), slog.Int("status", status),
			slog.String("request_id", requestIDFrom(r.Context())))
		h.renderAssistant(w, r, status, "", sentence)
		return
	}
	http.Redirect(w, r, approvals.RedirectFor(origin), http.StatusSeeOther)
}
