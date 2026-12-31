package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// exampleKeys returns the active NAME= assignments of the tracked example
// settings file, in order. The file is parsed as text, never sourced.
func exampleKeys(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=`)
	var keys []string
	for _, line := range strings.Split(string(raw), "\n") {
		if m := re.FindStringSubmatch(line); m != nil {
			keys = append(keys, m[1])
		}
	}
	return keys
}

// proxyOnly names the one example key the application never reads: Caddy does.
var proxyOnly = map[string]bool{"GYST_TLS_HOSTNAME": true}

// synthetic is a valid generated value per setting and the field it must
// reach, written independently of Load so a swapped mapping fails.
var synthetic = []struct {
	key, value string
	field      func(Config) string
	want       string
}{
	{"GYST_PASSWORD_HASH", "gen-hash-0001", func(c Config) string { return c.PasswordHash }, "gen-hash-0001"},
	{"GYST_AUTH_DISABLED", "1", func(c Config) string { return fmt.Sprint(c.AuthDisabled) }, "true"},
	{"GYST_RECOVERY_ADDR", "127.0.0.1:8082", func(c Config) string { return c.RecoveryAddr }, "127.0.0.1:8082"},
	{"GYST_TAILNET_IP", "100.64.0.9", func(c Config) string { return c.TailnetIP }, "100.64.0.9"},
	{"GYST_LAB_VOICE", "1", func(c Config) string { return fmt.Sprint(c.LabVoice) }, "true"},
	{"GYST_HEALTH_SYNC_TOKEN", "gen-sync-0002", func(c Config) string { return c.HealthSyncToken }, "gen-sync-0002"},
	{"GYST_N8N_EVENT_TOKEN", "gen-n8n-0003-" + strings.Repeat("x", 24), func(c Config) string { return c.N8NEventToken }, "gen-n8n-0003-" + strings.Repeat("x", 24)},
	{"GYST_N8N_WORKFLOWS", "1:gen-flow", func(c Config) string { return c.N8NWorkflows }, "1:gen-flow"},
	{"GYST_N8N_URL", "gen-n8n-url", func(c Config) string { return c.N8NURL }, "gen-n8n-url"},
	{"GYST_TIMEZONE", "America/Toronto", func(c Config) string { return c.Timezone }, "America/Toronto"},
	{"ALLOW_PUBLIC_CALENDAR_FEEDS", "true", func(c Config) string { return fmt.Sprint(c.AllowPublicFeeds) }, "true"},
	{"PORT", "9191", func(c Config) string { return c.Addr }, ":9191"},
	{"DB_PATH", "gen/db-0004.db", func(c Config) string { return c.DBPath }, "gen/db-0004.db"},
	{"HEVY_API_KEY", "gen-hevy-0005", func(c Config) string { return c.HevyAPIKey }, "gen-hevy-0005"},
	{"HEALTH_AI_PROVIDER", "gen-provider", func(c Config) string { return c.HealthAI.Provider }, "gen-provider"},
	{"HEALTH_AI_MODEL", "gen-model-0006", func(c Config) string { return c.HealthAI.Model }, "gen-model-0006"},
	{"HEALTH_AI_VISION_MODEL", "gen-vision-0007", func(c Config) string { return c.HealthAI.VisionModel }, "gen-vision-0007"},
	{"ANTHROPIC_API_KEY", "gen-anth-0008", func(c Config) string { return c.HealthAI.AnthropicKey }, "gen-anth-0008"},
	{"OPENAI_API_KEY", "gen-oai-0009", func(c Config) string { return c.HealthAI.OpenAIKey }, "gen-oai-0009"},
	{"VAPID_PUBLIC_KEY", "gen-vpub-0010", func(c Config) string { return c.Push.PublicKey }, "gen-vpub-0010"},
	{"VAPID_PRIVATE_KEY", "gen-vpriv-0011", func(c Config) string { return c.Push.PrivateKey }, "gen-vpriv-0011"},
	{"VAPID_SUBSCRIBER", "mailto:gen@example.test", func(c Config) string { return c.Push.Subscriber }, "mailto:gen@example.test"},
	{"GITHUB_TOKEN", "gen-gh-0012", func(c Config) string { return c.Providers.GitHubToken }, "gen-gh-0012"},
	{"JIRA_EMAIL", "gen@example.test", func(c Config) string { return c.Providers.JiraEmail }, "gen@example.test"},
	{"JIRA_API_TOKEN", "gen-jira-0013", func(c Config) string { return c.Providers.JiraToken }, "gen-jira-0013"},
	{"JIRA_BASE_URL", "https://jira.example.test", func(c Config) string { return c.Providers.JiraBaseURL }, "https://jira.example.test"},
	{"SLACK_BOT_TOKEN", "gen-slack-0014", func(c Config) string { return c.Providers.SlackToken }, "gen-slack-0014"},
	{"GYST_OAUTH_BASE_URL", "https://oauth.example.test", func(c Config) string { return c.OAuthBaseURL }, "https://oauth.example.test"},
	{"GYST_ZOHO_REGION", "CA", func(c Config) string { return c.ZohoRegion }, "ca"},
}

// Every setting in the example file, but the proxy-only one, is read by Load
// and reaches its own field; a new, unread or swapped key fails here.
func TestEveryExampleSettingLoadsIntoItsField(t *testing.T) {
	keys := exampleKeys(t)
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Errorf("the example file lists %s twice", k)
		}
		seen[k] = true
	}
	for k := range proxyOnly {
		if !seen[k] {
			t.Errorf("the proxy-only exception %s is gone from the example file; update proxyOnly", k)
		}
	}

	values := map[string]string{}
	byKey := map[string]bool{}
	for _, s := range synthetic {
		if byKey[s.key] {
			t.Fatalf("test table lists %s twice", s.key)
		}
		byKey[s.key] = true
		values[s.key] = s.value
	}
	for _, k := range keys {
		if !byKey[k] && !proxyOnly[k] {
			t.Errorf("the example file lists %s, which this test does not exercise through Load", k)
		}
	}
	for _, s := range synthetic {
		if !seen[s.key] {
			t.Errorf("the test table has %s, which the example file does not list", s.key)
		}
	}

	asked := map[string]bool{}
	getenv := func(k string) string { asked[k] = true; return values[k] }
	c, err := Load(nil, getenv, noFiles)
	if err != nil {
		t.Fatalf("Load with every example setting: %v", err)
	}
	for _, s := range synthetic {
		if !asked[s.key] {
			t.Errorf("Load never read %s", s.key)
		}
		if got := s.field(c); got != s.want {
			t.Errorf("%s reached the wrong field or value", s.key)
		}
	}
	for k := range proxyOnly {
		if asked[k] {
			t.Errorf("%s is for the proxy only, yet Load reads it", k)
		}
	}
}
