package config

import (
	"strconv"
	"strings"
	"testing"
)

// Values here are generated markers, never real settings.

var blankValues = map[string]string{
	"empty": "", "spaces": "   ", "tabs": "\t\t", "newline": " \n ",
	"unicode": "\u00a0\u2003\u3000", "mixed": " \t\u2003 ",
}

type secretLine struct {
	envName string // variable that feeds it
	prefix  string // summary line prefix
}

var secretLines = []secretLine{
	{"GYST_PASSWORD_HASH", "GYST_PASSWORD_HASH: "},
	{"GYST_HEALTH_SYNC_TOKEN", "GYST_HEALTH_SYNC_TOKEN: "},
	{"GYST_N8N_EVENT_TOKEN", "GYST_N8N_EVENT_TOKEN: "},
	{"GYST_N8N_WORKFLOWS", "GYST_N8N_WORKFLOWS: "},
	{"GYST_N8N_URL", "GYST_N8N_URL: "},
	{"HEVY_API_KEY", "HEVY_API_KEY: "},
	{"ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY: "},
	{"OPENAI_API_KEY", "OPENAI_API_KEY: "},
	{"GITHUB_TOKEN", "GITHUB_TOKEN: "},
	{"SLACK_BOT_TOKEN", "SLACK_BOT_TOKEN: "},
}

func summaryLine(t *testing.T, c Config, prefix string) string {
	t.Helper()
	for _, l := range c.Summary() {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	t.Fatalf("no summary line %q", prefix)
	return ""
}

func TestWhitespaceOnlySecretIsNeverConfigured(t *testing.T) {
	for _, sl := range secretLines {
		for kind, blank := range blankValues {
			// Direct value and a file value. A file's one trailing newline is
			// trimmed by Load; an all-whitespace file may still reach Summary.
			for route, run := range map[string]func() (Config, error){
				"direct": func() (Config, error) { return Load(nil, env(sl.envName, blank), noFiles) },
				"file": func() (Config, error) {
					return Load(nil, env(sl.envName+"_FILE", "/synthetic/v"), files(map[string]string{"/synthetic/v": blank}))
				},
			} {
				c, err := run()
				if err != nil {
					continue // rejected outright, such as an empty file: nothing displayed
				}
				if got := summaryLine(t, c, sl.prefix); got != sl.prefix+"NOT CONFIGURED" {
					t.Errorf("%s %s %s: summary says %q", sl.envName, route, kind, got)
				}
			}
		}
	}
}

func TestPaddedValidSecretStaysConfiguredAndKeepsItsBytes(t *testing.T) {
	marker := "  gen-marker-0001  "
	c, err := Load(nil, env("HEVY_API_KEY", marker, "GYST_PASSWORD_HASH", marker, "GYST_HEALTH_SYNC_TOKEN", marker), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.HevyAPIKey != marker || c.PasswordHash != marker || c.HealthSyncToken != marker {
		t.Fatal("loaded bytes of a padded secret changed")
	}
	for _, p := range []string{"HEVY_API_KEY: ", "GYST_PASSWORD_HASH: ", "GYST_HEALTH_SYNC_TOKEN: "} {
		if got := summaryLine(t, c, p); got != p+"CONFIGURED" {
			t.Errorf("%q", got)
		}
	}
	for _, l := range c.Summary() {
		if strings.Contains(l, "gen-marker") {
			t.Errorf("summary leaks the marker: %q", l)
		}
	}
}

func TestN8NStateKeepsInvalidAndTreatsBlankAsNotConfigured(t *testing.T) {
	long := strings.Repeat("a", 32)
	for tok, want := range map[string]string{
		"": "NOT CONFIGURED", "   ": "NOT CONFIGURED", "\u00a0\u2003": "NOT CONFIGURED",
		"short":                "INVALID, endpoint off (too short or contains whitespace)",
		long[:16] + " " + long: "INVALID, endpoint off (too short or contains whitespace)",
		long:                   "CONFIGURED",
	} {
		if got := n8nTokenState(tok); got != want {
			t.Errorf("n8nTokenState(%q) = %q, want %q", tok, got, want)
		}
	}
}

func TestBlankGroupedAndNestedSettingsAreNotConfigured(t *testing.T) {
	blank := "  \t "
	c := Config{
		Push:      Push{PublicKey: "x", PrivateKey: blank, Subscriber: "y"},
		Providers: Providers{GitHubToken: blank, JiraEmail: "e", JiraToken: blank, JiraBaseURL: blank, SlackToken: blank},
		HealthAI:  HealthAI{AnthropicKey: blank, OpenAIKey: blank},
	}
	for _, line := range c.Summary() {
		switch {
		case strings.HasPrefix(line, "VAPID"):
			if !strings.HasSuffix(line, "NOT CONFIGURED") {
				t.Errorf("%q", line)
			}
		case strings.HasPrefix(line, "JIRA (email, token)"), strings.HasPrefix(line, "JIRA_BASE_URL"),
			strings.HasPrefix(line, "GITHUB_TOKEN"), strings.HasPrefix(line, "SLACK_BOT_TOKEN"),
			strings.HasPrefix(line, "ANTHROPIC_API_KEY"), strings.HasPrefix(line, "OPENAI_API_KEY"):
			if !strings.HasSuffix(line, "NOT CONFIGURED") {
				t.Errorf("%q", line)
			}
		}
	}
	for _, want := range []string{"github: NOT CONFIGURED", "jira token: NOT CONFIGURED", "jira base url: NOT CONFIGURED", "slack: NOT CONFIGURED"} {
		if !strings.Contains(c.Providers.String(), want) {
			t.Errorf("Providers.String() = %q, want %q", c.Providers.String(), want)
		}
	}
	if !strings.Contains(c.HealthAI.String(), "anthropic key: NOT CONFIGURED") || !strings.Contains(c.HealthAI.String(), "openai key: NOT CONFIGURED") {
		t.Errorf("HealthAI.String() = %q", c.HealthAI.String())
	}
	if c.Push.String() != "config.Push{configured: false}" {
		t.Errorf("Push.String() = %q", c.Push.String())
	}
}

func TestListenPortRule(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"", 8080, false}, {"   ", 8080, false}, {" 9090 ", 9090, false}, {"0009", 9, false},
		{"+80", 80, false}, {"1", 1, false}, {"65535", 65535, false},
		{"0", 0, true}, {"65536", 0, true}, {"-1", 0, true}, {"80x", 0, true}, {"http", 0, true}, {"1e3", 0, true},
	}
	for _, c := range cases {
		got, err := ListenPort(env("PORT", c.in))
		if (err != nil) != c.wantErr || (err == nil && got != c.want) {
			t.Errorf("ListenPort(%q) = %d, %v", c.in, got, err)
		}
		// Load applies the same rule to its -addr default.
		cfg, lerr := Load(nil, env("PORT", c.in), noFiles)
		if (lerr != nil) != c.wantErr {
			t.Errorf("Load(PORT=%q) error = %v, want error %v", c.in, lerr, c.wantErr)
		}
		if lerr == nil && cfg.Addr != ":"+itoa(c.want) {
			t.Errorf("Load(PORT=%q).Addr = %q", c.in, cfg.Addr)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestFlagKindsMatchTheRegisteredFlags(t *testing.T) {
	want := map[string]bool{
		"addr": false, "passwordhash": true, "db": false, "migrations": false, "sync-migrations": false,
		"seed-file": false, "templates": false, "static": false, "seed": true,
	}
	got := FlagKinds()
	if len(got) != len(want) {
		t.Fatalf("flags = %v, want %v", got, want)
	}
	for name, isBool := range want {
		if k, ok := got[name]; !ok || k != isBool {
			t.Errorf("flag %s: bool=%v present=%v, want bool=%v", name, k, ok, isBool)
		}
	}
	if PasswordHashFlag != "passwordhash" {
		t.Error("the shared flag name changed")
	}
}
