package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/services"
)

// Settings → Calendar feed (GYST-220). Only the SHA-256 of the feed token is
// stored, so the links can be shown once only: on the answer to the request
// that made them, never on a later page (Jay's answer 378). Making, replacing
// and turning off need the GYST password, and each writes one audit row in the
// same transaction as the change.

const (
	feedMsgPassword = "Incorrect password. Nothing was changed."
	feedMsgFailed   = "The calendar feed could not be changed. Nothing was changed."
	feedMsgHTTPS    = "Feed links can only be made over HTTPS. Nothing was changed."
	feedMsgCreated  = "Feed links made. Copy them now: they are shown only this once."
	feedMsgReplaced = "New feed links made, and the old links stopped working. Copy these now: they are shown only this once."
	feedMsgRevoked  = "Feed turned off. Every old link stopped working."
	feedMsgWasOff   = "The feed was already off."
)

// calendarFeedChanger is the part of the service the feed form calls. The
// Handler reaches it through an unexported field so a test can make the change
// fail (GYST-220 c2); nil means h.Service.
type calendarFeedChanger interface {
	CalendarFeedOn() (bool, error)
	GenerateCalendarToken(ctx context.Context, who repository.AuditEvent) (string, repository.CalendarFeedChange, error)
	RevokeCalendarToken(ctx context.Context, who repository.AuditEvent) (repository.CalendarFeedChange, error)
}

// calendarFeedView is what settings.html shows in the Calendar feed card.
// Links is set only on the one answer that made them.
type calendarFeedView struct {
	On     bool
	Links  *calendarFeedLinks
	Notice string
	Error  string
}

type calendarFeedLinks struct {
	All, Courses, Projects string
}

// feedNotice maps the ?feed= redirect marker of a revoke to fixed text.
func feedNotice(marker string) string {
	switch marker {
	case "off":
		return feedMsgRevoked
	case "already_off":
		return feedMsgWasOff
	}
	return ""
}

func (h *Handler) feedChanger() calendarFeedChanger {
	if h.feedService != nil {
		return h.feedService
	}
	return h.Service
}

// calendarFeedWho is the actor part of a feed audit row; the service sets the
// action, outcome and detail.
func calendarFeedWho(r *http.Request) repository.AuditEvent {
	ingress, _, _ := loginClient(r)
	return repository.AuditEvent{
		ActorType: services.AuditActorHuman, ActorRef: services.SessionActorRef(sessionToken(r)),
		Ingress: ingress, TargetRef: "settings:calendar_feed", RequestID: requestIDFrom(r.Context()),
	}
}

// calendarFeedAudit writes the rows that are not part of a change: a wrong
// password, and the failed row after a change rolled back. A failure here is
// logged by action and request id only.
func (h *Handler) calendarFeedAudit(r *http.Request, action, outcome string) {
	e := calendarFeedWho(r)
	e.Action, e.Outcome = action, outcome
	if err := h.Service.RecordAudit(r.Context(), e); err != nil {
		h.log().Error("audit write failed", "action", action, "request_id", requestIDFrom(r.Context()))
	}
}

// feedLinkBase is the origin the links are built from: the Origin header, which
// requireSameOrigin has already matched to Host, not Host with
// X-Forwarded-Proto (GYST-220 c6). A browser always sends Origin on a form post,
// so none means this is not the Settings form. Links must be https, except on a
// loopback name for local work: an http link would carry the token in clear.
func feedLinkBase(r *http.Request) (base string, httpsOK bool, present bool) {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return "", false, false
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" {
		return "", false, false
	}
	base = parsed.Scheme + "://" + parsed.Host
	if parsed.Scheme == "https" {
		return base, true, true
	}
	switch parsed.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return base, true, true
	}
	return base, false, true
}

// calendarFeedPost is POST /settings/calendar-token, the guards of /settings/ai:
// POST only, same origin, a body cap, a known action, an Origin to build the
// links from, the login throttle and the GYST password. Then one transaction
// changes the digest and writes the row. A new token is answered with the
// Settings page and its links (200, no redirect, so no URL or Location ever
// holds the token); a revoke redirects.
func (h *Handler) calendarFeedPost(w http.ResponseWriter, r *http.Request) {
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
	action := r.PostForm.Get("action")
	if action != "generate" && action != "revoke" {
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	base, httpsOK, present := feedLinkBase(r)
	if !present {
		http.Error(w, "missing origin", http.StatusBadRequest)
		return
	}
	// Only a new token needs a safe origin: turning the feed off over plain
	// http must still work.
	if action == "generate" && !httpsOK {
		h.renderSettings(w, r, http.StatusBadRequest, aiForm{FeedError: feedMsgHTTPS})
		return
	}

	// Step-up. The login throttle counts these attempts too (shared with
	// /settings/ai), so this form can't guess the password faster than /login.
	ingress, key, client := loginClient(r)
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		h.renderSettings(w, r, http.StatusTooManyRequests, aiForm{FeedError: throttledMessage})
		return
	}
	defer attempt.Release()
	if err := h.Auth.VerifyPassword(r.PostForm.Get("password")); err != nil {
		if !errors.Is(err, services.ErrInvalidCredentials) {
			serverError(w, err)
			return
		}
		attempt.Fail()
		h.calendarFeedAudit(r, services.AuditActionReauthFailed, services.AuditOutcomeFailed)
		h.renderSettings(w, r, http.StatusUnauthorized, aiForm{FeedError: feedMsgPassword})
		return
	}
	attempt.Succeed()

	feed := h.feedChanger()
	if action == "revoke" {
		change, err := feed.RevokeCalendarToken(r.Context(), calendarFeedWho(r))
		if err != nil {
			h.calendarFeedFailed(w, r, services.AuditActionCalendarFeedRevoke)
			return
		}
		marker := "off"
		if change == repository.CalendarFeedAlreadyOff {
			marker = "already_off"
		}
		http.Redirect(w, r, "/settings?feed="+marker+"#calendar-feed", http.StatusSeeOther)
		return
	}

	// Only for naming the failed row: the transaction decides create or
	// replace for the success row itself.
	failedAction := services.AuditActionCalendarFeedCreate
	if on, err := feed.CalendarFeedOn(); err == nil && on {
		failedAction = services.AuditActionCalendarFeedReplace
	}
	token, change, err := feed.GenerateCalendarToken(r.Context(), calendarFeedWho(r))
	if err != nil {
		h.calendarFeedFailed(w, r, failedAction)
		return
	}
	notice := feedMsgCreated
	if change == repository.CalendarFeedReplaced {
		notice = feedMsgReplaced
	}
	links := &calendarFeedLinks{
		All:      base + "/calendar/feed/" + token + ".ics",
		Courses:  base + "/calendar/feed/" + token + "/courses.ics",
		Projects: base + "/calendar/feed/" + token + "/projects.ics",
	}
	h.renderSettings(w, r, http.StatusOK, aiForm{FeedNotice: notice, FeedLinks: links})
}

// calendarFeedFailed answers a change that rolled back: fixed text, no links,
// nothing from the error (it is logged by action and request id only), then a
// best-effort failed row outside the rolled-back transaction.
func (h *Handler) calendarFeedFailed(w http.ResponseWriter, r *http.Request, action string) {
	h.log().Error("calendar feed change failed", "action", action, "request_id", requestIDFrom(r.Context()))
	h.calendarFeedAudit(r, action, services.AuditOutcomeFailed)
	http.Error(w, feedMsgFailed, http.StatusInternalServerError)
}
