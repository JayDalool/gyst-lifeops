package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"lifeops-tracker/internal/healthcoach"
	"lifeops-tracker/internal/services"
	"lifeops-tracker/internal/spendmeter"
)

// Settings → AI spending (GYST-199, PR B): month-to-date spend in USD with a
// CAD figure for display, the warning and stop lines, amounts held until Jay
// reads the Console, and the correction form. Money is USD everywhere; CAD is
// never an input to a decision.

const (
	spendMsgCorrected    = "Correction saved. The held amount was lowered."
	spendMsgPassword     = "Incorrect password. Nothing was changed."
	spendMsgAmount       = "Enter the amount the Console shows in dollars, for example 1.25."
	spendMsgNotBilled    = "If the Console billed nothing, enter 0. For a lower amount, choose the other option."
	spendMsgReason       = "Choose what the Console showed."
	spendMsgRefused      = "Nothing was changed. The amount is above what is held, or the row can no longer be corrected."
	spendMsgAlready      = "Nothing was changed. This row was already corrected."
	spendMsgNoLedger     = "The spending record can't be read, so nothing was changed."
	spendTelephoneRow    = "Telephone: not set up. Limit US$8.00 a month, separate from AI."
	spendReadErrorText   = "The spending record can't be read. No amount is shown and AI is refused until it can be."
	spendBodyLimit       = 16 << 10
	spendLastBarMicro    = int64(30_000_000)
	spendReasonNotBilled = "not_billed"
	spendReasonLess      = "billed_less"
)

// The dated CAD rate; variables only so a test can feed a bad one.
var (
	cadRate     = services.USDCADRate
	cadRateDate = services.USDCADRateDate
)

// spendHeldView is one correctable row.
type spendHeldView struct {
	ID    int64
	Day   string
	Kind  string // "Coach" or "Photo"
	Model string
	Held  string // "US$1.23"
}

// spendView is what settings.html shows in the AI spending card.
type spendView struct {
	Show      bool // false only when no ledger is wired (tests, odd setups)
	ReadError bool
	ReadText  string

	Month     string // "US$12.34"
	CAD       string // "C$17.58"; "" when not shown
	CADNote   string
	BarValue  string // 0..30, for the progress element
	LevelText string // normal, warning, stopped lines
	Level     string // "none", "normal", "warning", "stopped20", "stopped30"

	InFlight      bool
	Paused        bool
	AboveEstimate bool
	NoPrice       []string
	Last          string
	Held          []spendHeldView
	Opus          []string

	Telephone  string
	EnvManaged bool
	Notice     string
	Error      string
}

func (h *Handler) spendNote(micro int64) (usd, cad string) {
	usd = services.FormatUSD(micro)
	if c, ok := services.FormatCAD(micro, cadRate, cadRateDate, h.Ledger.Now()); ok {
		cad = c
	}
	return usd, cad
}

func spendKind(agent string) string {
	if agent == "camera" {
		return "Photo"
	}
	return "Coach"
}

// spendCard builds the card. notice and errText are the fixed messages of the
// last correction attempt, if any.
func (h *Handler) spendCard(ctx context.Context, ai aiSettingsData, notice, errText string) spendView {
	v := spendView{Telephone: spendTelephoneRow, EnvManaged: ai.EnvManaged, Notice: notice, Error: errText}
	if h.Ledger == nil {
		return v
	}
	v.Show = true
	snap, err := h.Ledger.Snapshot(ctx)
	if err != nil {
		// No amount at all: a half-read figure would be worse than none.
		v.ReadError, v.ReadText = true, spendReadErrorText
		return v
	}
	usd, cad := h.spendNote(snap.CountedMicro)
	v.Month, v.CAD = usd, cad
	if cad == "" {
		v.CADNote = "CAD not shown."
	} else {
		v.CADNote = fmt.Sprintf("CAD is an estimate before tax, for display only, at %.4f (%s, %s). Limits are in USD.", cadRate, services.USDCADSource, cadRateDate)
		if services.CADRateStale(cadRateDate, h.Ledger.Now()) {
			v.CADNote += fmt.Sprintf(" This rate is more than %d days old, so the CAD figure may be off.", services.CADStaleDays)
		}
	}
	bar := min(snap.CountedMicro, spendLastBarMicro)
	v.BarValue = strconv.FormatFloat(float64(bar)/1e6, 'f', 2, 64)

	switch {
	case snap.Level == spendmeter.LevelHardCap:
		v.Level, v.LevelText = "stopped30", "Stopped at US$30.00: all AI is refused until the 1st."
	case snap.Level == spendmeter.LevelOperating:
		v.Level, v.LevelText = "stopped20", "Stopped at US$20.00: questions and photos are refused until the 1st."
	case snap.Level == spendmeter.LevelWarning:
		v.Level, v.LevelText = "warning", "Warning: past US$15.00 this month. Questions and photos stop at US$20.00."
	case snap.CountedMicro == 0:
		v.Level, v.LevelText = "none", "No AI spending this month."
	default:
		v.Level, v.LevelText = "normal", "Within the US$15.00 warning line."
	}
	v.InFlight, v.Paused, v.AboveEstimate = snap.InFlight > 0, snap.Paused, snap.AboveEstimate
	if snap.HasReading {
		v.Last = fmt.Sprintf("Last reading: %s on %s.", services.FormatUSD(snap.LastMicro), snap.LastAt)
	} else {
		v.Last = "No reading yet."
	}
	for _, row := range snap.Held {
		v.Held = append(v.Held, spendHeldView{ID: row.ID, Day: row.Day, Kind: spendKind(row.Agent), Model: row.Model, Held: services.FormatUSD(row.HeldMicro)})
	}
	v.NoPrice, v.Opus = h.spendModelNotes(ai)
	return v
}

// spendModelNotes says which saved or environment models have no price row
// (AI is refused for them) and when Opus was asked for, by name and source.
func (h *Handler) spendModelNotes(ai aiSettingsData) (noPrice, opus []string) {
	provider, chat, photo, source := ai.Provider, ai.ChatModel, ai.PhotoModel, "set in Settings"
	on := ai.KeySaved
	if ai.EnvManaged {
		on, source = h.Coach != nil, "set by the server environment"
		provider, chat, photo = "", h.AIEnvChatModel, h.AIEnvPhotoModel
		if h.Coach != nil {
			provider = h.Coach.Name()
		}
	}
	if !on {
		return nil, nil
	}
	resolve := func(model string, photoUse bool) string {
		if model != "" {
			return model
		}
		if provider == services.AIProviderAnthropic {
			return healthcoach.DefaultAnthropicModel
		}
		if photoUse {
			return healthcoach.DefaultOpenAIVisionModel
		}
		return healthcoach.DefaultOpenAIModel
	}
	for _, use := range []struct {
		label, model string
		photo        bool
	}{{"chat", chat, false}, {"photos", photo, true}} {
		m := resolve(use.model, use.photo)
		if use.photo && provider == services.AIProviderOpenAI {
			// OpenAI publishes no image price, so every OpenAI photo is refused
			// whatever model is chosen (the meter refuses it before any send).
			noPrice = append(noPrice, fmt.Sprintf("Photos are refused with OpenAI (%s): no image price is published. Use Anthropic for photos.", m))
			continue
		}
		if !spendmeter.HasPrice(m) {
			noPrice = append(noPrice, fmt.Sprintf("No verified price for %s, so AI %s is refused until one is added.", m, use.label))
		}
		if provider == services.AIProviderAnthropic && spendmeter.IsOpus(m) {
			opus = append(opus, fmt.Sprintf("Opus is on for %s (%s), %s. It costs about twice as much as Sonnet.", use.label, m, source))
		}
	}
	return noPrice, opus
}

// coachSpendWarning is the Coach page's 15.00 warning, or "" below the line or
// when the ledger can't be read (the stop sentences cover that case).
func (h *Handler) coachSpendWarning(ctx context.Context) string {
	if h.Ledger == nil {
		return ""
	}
	counted, err := h.Ledger.Counted(ctx)
	if err != nil || spendmeter.LevelFor(counted) < spendmeter.LevelWarning {
		return ""
	}
	return fmt.Sprintf("AI spending this month is %s, past the US$15.00 warning. Questions and photos stop at US$20.00.", services.FormatUSD(counted))
}

// parseConsoleAmount reads dollars as the Console shows them ("1.25", "0",
// "3") into micro-USD. No sign, no exponent, at most six decimals.
func parseConsoleAmount(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(whole) > 3 || len(frac) > 6 {
		return 0, false
	}
	for _, part := range []string{whole, frac} {
		for _, c := range part {
			if c < '0' || c > '9' {
				return 0, false
			}
		}
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	micro := w * 1_000_000
	if frac != "" {
		f, err := strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
		if err != nil {
			return 0, false
		}
		micro += f
	}
	return micro, true
}

// aiSpendCorrectPost is POST /settings/ai/correct. Same guards as /settings/ai:
// POST only, same origin, the login throttle, the GYST password. It works when
// the environment manages the provider, since a held amount is spend either way.
func (h *Handler) aiSpendCorrectPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		methodNotAllowed(w)
		return
	}
	if requireSameOrigin(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, spendBodyLimit)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	fail := func(status int, text string) {
		h.renderSettings(w, r, status, aiForm{SpendError: text})
	}
	if h.Ledger == nil {
		fail(http.StatusServiceUnavailable, spendMsgNoLedger)
		return
	}

	ingress, key, client := loginClient(r)
	attempt := h.admitLogin(ingress, key, client)
	if attempt == nil {
		fail(http.StatusTooManyRequests, throttledMessage)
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
		fail(http.StatusUnauthorized, spendMsgPassword)
		return
	}
	attempt.Succeed()

	rowID, err := strconv.ParseInt(r.PostForm.Get("row"), 10, 64)
	micro, okAmount := parseConsoleAmount(r.PostForm.Get("amount"))
	if err != nil || rowID <= 0 || !okAmount {
		fail(http.StatusBadRequest, spendMsgAmount)
		return
	}
	var reason string
	switch r.PostForm.Get("reason") {
	case spendReasonNotBilled:
		reason = spendmeter.ReasonNotBilled
	case spendReasonLess:
		reason = spendmeter.ReasonBilledLess
	default:
		fail(http.StatusBadRequest, spendMsgReason)
		return
	}
	if reason == spendmeter.ReasonNotBilled && micro != 0 {
		fail(http.StatusBadRequest, spendMsgNotBilled)
		return
	}
	if err := h.Ledger.Correct(r.Context(), rowID, micro, reason, spendmeter.Who{
		ActorRef: services.SessionActorRef(sessionToken(r)), Ingress: ingress, RequestID: requestIDFrom(r.Context()),
	}); err != nil {
		if errors.Is(err, spendmeter.ErrCorrectionRefused) {
			if done, cerr := h.Ledger.Corrected(r.Context(), rowID); cerr == nil && done {
				fail(http.StatusConflict, spendMsgAlready)
				return
			}
			fail(http.StatusConflict, spendMsgRefused)
			return
		}
		serverError(w, err)
		return
	}
	http.Redirect(w, r, "/settings?spend=corrected#ai-spend", http.StatusSeeOther)
}

func spendNotice(marker string) string {
	if marker == "corrected" {
		return spendMsgCorrected
	}
	return ""
}
