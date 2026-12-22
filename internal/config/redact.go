package config

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// A Config holds every secret as a plain string, so a stray print, log or JSON
// encode of the struct (or of Push, Providers, HealthAI) must not dump them.
// Each type prints only names, states and non-secret values: String and
// GoString cover %v and %#v, Format covers the other verbs fmt hands to a
// Formatter (%s, %d, %t, %x ...), LogValue covers slog, and MarshalJSON covers
// encoding/json. Known exceptions: fmt never calls Format for %p or %w on a
// value that is not an error, and prints the fields by reflection. Never format
// these structs with %p or %w, and keep every secret in an exported field.
// fmt also prints an unexported field of a wrapper by reflection, skipping
// these methods; hiddenfield_test.go fails when such a field holds one of them.

func (c Config) String() string   { return "config.Config{" + strings.Join(c.Summary(), "; ") + "}" }
func (c Config) GoString() string { return c.String() }
func (c Config) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, c.String())
}
func (c Config) LogValue() slog.Value         { return slog.StringValue(c.String()) }
func (c Config) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

func (p Push) String() string {
	return fmt.Sprintf("config.Push{configured: %t}", p.display())
}
func (p Push) GoString() string { return p.String() }
func (p Push) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, p.String())
}
func (p Push) LogValue() slog.Value         { return slog.StringValue(p.String()) }
func (p Push) MarshalJSON() ([]byte, error) { return json.Marshal(p.String()) }

func (p Providers) String() string {
	return fmt.Sprintf("config.Providers{github: %s, jira email: %s, jira token: %s, jira base url: %s, slack: %s}",
		state(has(p.GitHubToken)), state(has(p.JiraEmail)), state(has(p.JiraToken)),
		state(has(p.JiraBaseURL)), state(has(p.SlackToken)))
}
func (p Providers) GoString() string { return p.String() }
func (p Providers) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, p.String())
}
func (p Providers) LogValue() slog.Value         { return slog.StringValue(p.String()) }
func (p Providers) MarshalJSON() ([]byte, error) { return json.Marshal(p.String()) }

func (h HealthAI) String() string {
	return fmt.Sprintf("config.HealthAI{provider: %q, model: %q, vision model: %q, anthropic key: %s, openai key: %s}",
		h.Provider, h.Model, h.VisionModel, state(has(h.AnthropicKey)), state(has(h.OpenAIKey)))
}
func (h HealthAI) GoString() string { return h.String() }
func (h HealthAI) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, h.String())
}
func (h HealthAI) LogValue() slog.Value         { return slog.StringValue(h.String()) }
func (h HealthAI) MarshalJSON() ([]byte, error) { return json.Marshal(h.String()) }
