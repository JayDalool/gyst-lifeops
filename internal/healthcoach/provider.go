// Package healthcoach is GYST's provider-neutral Health Coach (Issue #64).
//
// GYST owns the context, the tools and the memory; a Provider only turns a
// request into a reply. Nothing here is trained on Jay's data: every answer
// is built from live, minimal context and allowlisted read-only tools.
//
// Privacy rules enforced in this package:
//   - provider calls are server-side; keys never reach templates, JS or logs
//   - provider errors are replaced by fixed messages before they leave here
//   - prompts and replies are never logged
package healthcoach

import (
	"context"
	"encoding/json"
	"errors"

	"lifeops-tracker/internal/spendmeter"
)

// Message is one visible turn of the conversation.
type Message struct {
	Role string // "user" or "assistant"
	Text string
}

// Tool is an allowlisted, read-only capability the model may call. Run gets
// the raw JSON input and returns a compact JSON result for the model.
type Tool struct {
	Name        string
	Description string
	// Properties is the JSON-schema "properties" object; nil means no input.
	Properties map[string]any
	Required   []string
	Run        func(ctx context.Context, input json.RawMessage) (string, error)
}

// Request is everything a provider needs for one reply.
type Request struct {
	System  string
	History []Message // oldest first; the last entry is the user's question
	Tools   []Tool
}

// Response is the coach's reply. Action, when set, is one of Destinations.
type Response struct {
	Text      string
	Action    string
	ToolsUsed []string
}

// Provider produces one reply. Implementations run the tool loop themselves
// because each vendor's tool format differs.
type Provider interface {
	Name() string
	Respond(ctx context.Context, req Request) (Response, error)
}

// Errors safe to show to the user. Providers map every failure to one of
// these; vendor error text never reaches the page.
var (
	ErrNotConfigured = errors.New("The Health Coach isn't set up yet")
	ErrUnavailable   = errors.New("The Health Coach couldn't answer right now. Try again in a minute")
	ErrBusy          = errors.New("The Health Coach is busy. Try again in a moment")
	ErrDeclined      = errors.New("The Health Coach can't help with that request")
	// Anthropic money failures (#243). Handlers show both as 502: the camera
	// page replaces any 503 with "set up yet".
	ErrCreditExhausted = errors.New("The AI credit has run out. Add credit in the Anthropic Console, or switch provider in Settings.")
	ErrSpendLimit      = errors.New("The monthly AI spend limit is reached. Raise it in the Anthropic Console, or switch provider in Settings.")
	// Spend-guard refusals (GYST-199). Nothing was sent when one of these shows.
	ErrSpendPaused           = errors.New("AI is paused because several recent answers could not be confirmed. Nothing was sent. Try again later.")
	ErrSpendOperatingLimit   = errors.New("The AI budget for this month is used up for questions and photos. It opens again on the 1st.")
	ErrSpendHardCap          = errors.New("AI is off for the rest of this month because the monthly limit is reached. It opens again on the 1st.")
	ErrSpendRoom             = errors.New("This request is larger than what is left of this month's AI budget, so nothing was sent. A shorter question or a smaller photo may still go through.")
	ErrSpendNoPrice          = errors.New("This AI model has no verified price, so nothing was sent. In Settings, choose a priced model: claude-sonnet-5-5 for Anthropic, gpt-6.1-sol for OpenAI chat.")
	ErrSpendTooLarge         = errors.New("This is too large to send to AI. Shorten the question or use a smaller photo.")
	ErrSpendLedgerUnreadable = errors.New("AI is off because the spending record could not be read. Nothing was sent. Check the database, then try again.")
	ErrSpendRefused          = errors.New("This AI request was refused by the spend guard, so nothing was sent.")
)

// SpendRefusals are the user-facing sentences for every spend-guard refusal.
// Handlers list them next to the provider errors so the page shows a sentence.
var SpendRefusals = []error{ErrSpendPaused, ErrSpendOperatingLimit, ErrSpendHardCap, ErrSpendRoom, ErrSpendNoPrice, ErrSpendTooLarge, ErrSpendLedgerUnreadable, ErrSpendRefused}

// Labels the adapters put on every call so the spend ledger can say what it
// paid for. Coach chat and meal photos are both normal-class spending.
var (
	coachLabel = spendmeter.Label{Agent: "coach", Task: "chat"}
	photoLabel = spendmeter.Label{Agent: "camera", Task: "meal_photo"}
)

// spendRefusal maps a spend-guard refusal to its user sentence, or nil when
// err is not one. Provider failures keep their existing mapping.
func spendRefusal(err error) error {
	switch {
	// Room errors wrap the line errors, so they are tested first: below the
	// line, a smaller request can still go, and the sentence says so.
	case errors.Is(err, spendmeter.ErrOperatingRoom), errors.Is(err, spendmeter.ErrHardRoom):
		return ErrSpendRoom
	case errors.Is(err, spendmeter.ErrPaused):
		return ErrSpendPaused
	case errors.Is(err, spendmeter.ErrOperatingLimit):
		return ErrSpendOperatingLimit
	case errors.Is(err, spendmeter.ErrHardCap):
		return ErrSpendHardCap
	case errors.Is(err, spendmeter.ErrNoPrice):
		return ErrSpendNoPrice
	case errors.Is(err, spendmeter.ErrLedgerUnreadable):
		return ErrSpendLedgerUnreadable
	case errors.Is(err, spendmeter.ErrTooLarge):
		return ErrSpendTooLarge
	case errors.Is(err, spendmeter.ErrNotWired), errors.Is(err, spendmeter.ErrNoLabel), errors.Is(err, spendmeter.ErrNotRecognised):
		return ErrSpendRefused
	}
	return nil
}

// Destinations is the navigation allowlist. The model may only name one of
// these keys; the server maps it to a route. Model-written URLs are never used.
var Destinations = map[string]struct{ Label, Path string }{
	"health_today":            {"Open Health Today", "/health"},
	"health_workout":          {"Open Workout", "/health/training"},
	"health_workout_progress": {"Open Workout progress", "/health/training?view=progress"},
	"health_nutrition":        {"Open Nutrition", "/health/nutrition"},
	"health_more":             {"Open Health More", "/health/more"},
	"health_plan":             {"Open Health plan", "/health/plan"},
	"health_progress":         {"Open weight history", "/health/progress"},
	"health_log_weight":       {"Log weight", "/health/progress#log"},
	"health_foods":            {"Open My foods", "/health/foods"},
	"health_checklist":        {"Open Daily checklist", "/health/checklist"},
}

// ActionTool lets the model attach one allowlisted navigation action.
func ActionTool(chosen *string) Tool {
	keys := make([]string, 0, len(Destinations))
	for k := range Destinations {
		keys = append(keys, k)
	}
	return Tool{
		Name:        "suggest_gyst_page",
		Description: "Attach one button that opens a GYST Health page relevant to your answer. Use at most once, only when the page helps.",
		Properties:  map[string]any{"destination": map[string]any{"type": "string", "enum": keys}},
		Required:    []string{"destination"},
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			var in struct {
				Destination string `json:"destination"`
			}
			if err := json.Unmarshal(input, &in); err != nil {
				return "", errors.New("invalid input")
			}
			if _, ok := Destinations[in.Destination]; !ok {
				return "", errors.New("unknown destination")
			}
			*chosen = in.Destination
			return `{"ok":true}`, nil
		},
	}
}
