package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
)

// env builds an injected getenv. Secret values in this file are fictional.
func env(pairs ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	return func(k string) string { return m[k] }
}

func noFiles(string) ([]byte, error) { return nil, os.ErrNotExist }

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
}

func load(t *testing.T, args []string, getenv func(string) string) (Config, error) {
	t.Helper()
	return Load(args, getenv, noFiles)
}

func TestDefaultsEqualTheOldFlagDefaults(t *testing.T) {
	c, err := load(t, nil, env())
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DBPath != "data/lifeops.db" || c.MigrationsDir != "migrations" ||
		c.SeedPath != "seeds/example.sql" || c.TemplateDir != "web/templates" ||
		c.StaticDir != "web/static" || !c.LoadSeed || c.GeneratePasswordHash {
		t.Fatalf("defaults changed: %+v", c)
	}
	if c.AllowPublicFeeds || c.AuthDisabled || c.LabVoice || c.Timezone != "" {
		t.Fatalf("env defaults changed: %+v", c)
	}
}

func TestEnvSuppliesDefaultsAndFlagsWin(t *testing.T) {
	e := env("PORT", "9090", "DB_PATH", "/app/data/lifeops.db")
	c, err := load(t, nil, e)
	if err != nil || c.Addr != ":9090" || c.DBPath != "/app/data/lifeops.db" {
		t.Fatalf("env defaults: %+v %v", c, err)
	}
	c, err = load(t, []string{"-addr", "127.0.0.1:1", "-db", "x.db", "-seed=false"}, e)
	if err != nil || c.Addr != "127.0.0.1:1" || c.DBPath != "x.db" || c.LoadSeed {
		t.Fatalf("flags must win: %+v %v", c, err)
	}
}

func TestBadPortNamesPORT(t *testing.T) {
	for _, port := range []string{"0", "-1", "65536", "70000", "abc", "80.5"} {
		_, err := load(t, nil, env("PORT", port))
		if err == nil || !strings.Contains(err.Error(), "PORT") {
			t.Errorf("PORT=%q: err = %v", port, err)
		}
	}
	for _, port := range []string{"1", "8080", "65535"} {
		if _, err := load(t, nil, env("PORT", port)); err != nil {
			t.Errorf("PORT=%q: %v", port, err)
		}
	}
}

func TestAuthDisabledOnlyForExactlyOne(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "true": false, "yes": false, "": false, "0": false, " 1": false, "1 ": false} {
		c, err := load(t, nil, env("GYST_AUTH_DISABLED", value))
		if err != nil || c.AuthDisabled != want {
			t.Errorf("GYST_AUTH_DISABLED=%q = %v (%v), want %v", value, c.AuthDisabled, err, want)
		}
	}
}

// GYST-293: the VX-1 lab page is on only for exactly "1", like GYST_AUTH_DISABLED,
// and its state is visible in the config summary.
func TestLabVoiceOnlyForExactlyOne(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "true": false, "yes": false, "": false, "0": false, " 1": false, "1 ": false} {
		c, err := load(t, nil, env("GYST_LAB_VOICE", value))
		if err != nil || c.LabVoice != want {
			t.Errorf("GYST_LAB_VOICE=%q = %v (%v), want %v", value, c.LabVoice, err, want)
		}
		if line := "GYST_LAB_VOICE: " + map[bool]string{true: "on", false: "off"}[want]; !strings.Contains(strings.Join(c.Summary(), "\n"), line) {
			t.Errorf("GYST_LAB_VOICE=%q: summary lacks %q", value, line)
		}
	}
}

func TestPublicFeedsUseParseBool(t *testing.T) {
	cases := map[string]bool{
		"1": true, "t": true, "T": true, "TRUE": true, "true": true, "True": true,
		"0": false, "f": false, "F": false, "FALSE": false, "false": false, "False": false,
		"": false, "yes": false, "on": false, " true": false, "tRuE": false,
	}
	for value, want := range cases {
		c, err := load(t, nil, env("ALLOW_PUBLIC_CALENDAR_FEEDS", value))
		if err != nil || c.AllowPublicFeeds != want {
			t.Errorf("ALLOW_PUBLIC_CALENDAR_FEEDS=%q = %v (%v), want %v", value, c.AllowPublicFeeds, err, want)
		}
	}
}

func TestInvalidTimezoneIsAnError(t *testing.T) {
	_, err := load(t, nil, env("GYST_TIMEZONE", "Mars/Base"))
	if err == nil || !strings.Contains(err.Error(), "GYST_TIMEZONE") {
		t.Fatalf("err = %v", err)
	}
}

func TestVapidTrioIsAllOrNothing(t *testing.T) {
	names := []string{"VAPID_PUBLIC_KEY", "VAPID_PRIVATE_KEY", "VAPID_SUBSCRIBER"}
	vals := []string{"pub-fictional", "priv-fictional", "mailto:a@example.test"}
	if c, err := load(t, nil, env()); err != nil || c.Push.Configured() {
		t.Fatalf("none: %+v %v", c.Push, err)
	}
	all := []string{}
	for i := range names {
		all = append(all, names[i], vals[i])
	}
	if c, err := load(t, nil, env(all...)); err != nil || !c.Push.Configured() || c.Push.PublicKey != "pub-fictional" {
		t.Fatalf("all: %+v %v", c.Push, err)
	}
	// every one- and two-element subset fails with the missing names
	for mask := 1; mask < 7; mask++ {
		var pairs []string
		for i := range names {
			if mask&(1<<i) != 0 {
				pairs = append(pairs, names[i], vals[i])
			}
		}
		_, err := load(t, nil, env(pairs...))
		if err == nil || !strings.Contains(err.Error(), "VAPID") {
			t.Errorf("mask %d: err = %v", mask, err)
			continue
		}
		for _, v := range vals {
			if strings.Contains(err.Error(), v) {
				t.Errorf("mask %d: error shows a value: %v", mask, err)
			}
		}
	}
	// whitespace-only counts as empty (values are trimmed as before)
	if _, err := load(t, nil, env("VAPID_PUBLIC_KEY", "  ", "VAPID_PRIVATE_KEY", " ", "VAPID_SUBSCRIBER", "")); err != nil {
		t.Fatalf("blank trio: %v", err)
	}
}

func TestJiraPairAndSingleTokens(t *testing.T) {
	if _, err := load(t, nil, env("JIRA_EMAIL", "dev@example.test")); err == nil || !strings.Contains(err.Error(), "JIRA_API_TOKEN") {
		t.Fatalf("email only: %v", err)
	}
	if _, err := load(t, nil, env("JIRA_API_TOKEN", "tok-fictional")); err == nil || !strings.Contains(err.Error(), "JIRA_EMAIL") {
		t.Fatalf("token only: %v", err)
	}
	c, err := load(t, nil, env("JIRA_EMAIL", " dev@example.test ", "JIRA_API_TOKEN", " tok-fictional ", "JIRA_BASE_URL", " https://team.atlassian.net ",
		"GITHUB_TOKEN", " gh-fictional\n", "SLACK_BOT_TOKEN", " sl-fictional "))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Providers
	if p.JiraEmail != "dev@example.test" || p.JiraToken != "tok-fictional" || p.JiraBaseURL != "https://team.atlassian.net" ||
		p.GitHubToken != "gh-fictional" || p.SlackToken != "sl-fictional" {
		t.Fatalf("providers: %+v", p)
	}
	// GitHub and Slack alone are fine
	if _, err := load(t, nil, env("GITHUB_TOKEN", "gh-fictional")); err != nil {
		t.Fatal(err)
	}
	if _, err := load(t, nil, env("SLACK_BOT_TOKEN", "sl-fictional")); err != nil {
		t.Fatal(err)
	}
}

func TestUntrimmedSettingsStayUntrimmed(t *testing.T) {
	c, err := load(t, nil, env("HEVY_API_KEY", " k ", "GYST_PASSWORD_HASH", " h ", "GYST_HEALTH_SYNC_TOKEN", " t ", "HEALTH_AI_PROVIDER", " Anthropic ", "HEALTH_AI_MODEL", " m "))
	if err != nil {
		t.Fatal(err)
	}
	if c.HevyAPIKey != " k " || c.PasswordHash != " h " || c.HealthSyncToken != " t " || c.HealthAI.Provider != " Anthropic " || c.HealthAI.Model != " m " {
		t.Fatalf("semantics changed: %+v", c)
	}
}

func TestSecretFiles(t *testing.T) {
	fs := files(map[string]string{
		"/run/secrets/hevy":   "hevy-fictional\n",
		"/run/secrets/empty":  "\n",
		"/run/secrets/github": "gh-fictional\r\n",
		"/run/secrets/two":    "two-fictional\n\n",
	})
	c, err := Load(nil, env("HEVY_API_KEY_FILE", "/run/secrets/hevy", "GITHUB_TOKEN_FILE", "/run/secrets/github"), fs)
	if err != nil || c.HevyAPIKey != "hevy-fictional" || c.Providers.GitHubToken != "gh-fictional" {
		t.Fatalf("read: %+v %v", c, err)
	}
	// only one trailing newline is removed
	c, err = Load(nil, env("HEVY_API_KEY_FILE", "/run/secrets/two"), fs)
	if err != nil || c.HevyAPIKey != "two-fictional\n" {
		t.Fatalf("one newline: %q %v", c.HevyAPIKey, err)
	}

	cases := []struct {
		name string
		e    func(string) string
		want string
	}{
		{"both", env("HEVY_API_KEY", "inline-fictional", "HEVY_API_KEY_FILE", "/run/secrets/hevy"), "HEVY_API_KEY"},
		{"unreadable", env("OPENAI_API_KEY_FILE", "/run/secrets/missing"), "OPENAI_API_KEY_FILE"},
		{"empty", env("GYST_PASSWORD_HASH_FILE", "/run/secrets/empty"), "GYST_PASSWORD_HASH_FILE"},
	}
	for _, tc := range cases {
		_, err := Load(nil, tc.e, fs)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", tc.name, err)
			continue
		}
		for _, leak := range []string{"inline-fictional", "hevy-fictional", "/run/secrets"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: error leaks %q: %v", tc.name, leak, err)
			}
		}
	}
	// every secret honours NAME_FILE
	for _, name := range []string{"HEVY_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GYST_HEALTH_SYNC_TOKEN", "GYST_PASSWORD_HASH",
		"VAPID_PUBLIC_KEY", "VAPID_PRIVATE_KEY", "GITHUB_TOKEN", "JIRA_API_TOKEN", "SLACK_BOT_TOKEN", "GYST_N8N_EVENT_TOKEN"} {
		_, err := Load(nil, env(name+"_FILE", "/run/secrets/missing"), fs)
		if err == nil || !strings.Contains(err.Error(), name+"_FILE") {
			t.Errorf("%s_FILE not honoured: %v", name, err)
		}
	}
}

func TestSummaryAndErrorsNeverShowSecrets(t *testing.T) {
	secrets := map[string]string{
		"HEVY_API_KEY": "hevy-secret-fictional", "ANTHROPIC_API_KEY": "anth-secret-fictional", "OPENAI_API_KEY": "oai-secret-fictional",
		"GYST_HEALTH_SYNC_TOKEN": "sync-secret-fictional", "GYST_PASSWORD_HASH": "$2a$10$hash-secret-fictional",
		"VAPID_PUBLIC_KEY": "vpub-secret-fictional", "VAPID_PRIVATE_KEY": "vpriv-secret-fictional", "VAPID_SUBSCRIBER": "mailto:vsub-secret@example.test",
		"GITHUB_TOKEN": "gh-secret-fictional", "JIRA_EMAIL": "jira-secret@example.test", "JIRA_API_TOKEN": "jira-secret-fictional",
		"JIRA_BASE_URL": "https://user:pw-secret-fictional@team.atlassian.net", "SLACK_BOT_TOKEN": "slack-secret-fictional",
	}
	var pairs []string
	for k, v := range secrets {
		pairs = append(pairs, k, v)
	}
	c, err := load(t, nil, env(pairs...))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(c.Summary(), "\n")
	for k, v := range secrets {
		if strings.Contains(text, v) {
			t.Errorf("summary shows %s", k)
		}
	}
	for _, want := range []string{"HEVY_API_KEY: CONFIGURED", "VAPID (web push): CONFIGURED", "SLACK_BOT_TOKEN: CONFIGURED"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
	empty, _ := load(t, nil, env())
	if t2 := strings.Join(empty.Summary(), "\n"); !strings.Contains(t2, "GITHUB_TOKEN: NOT CONFIGURED") || !strings.Contains(t2, "GYST_TIMEZONE: ") {
		t.Errorf("empty summary:\n%s", t2)
	}

	// half-set pair errors show names only
	pairs = append(pairs, "VAPID_SUBSCRIBER", "")
	_, err = load(t, nil, env(pairs...))
	if err == nil {
		t.Fatal("half-set VAPID should fail")
	}
	for k, v := range secrets {
		if strings.Contains(err.Error(), v) {
			t.Errorf("error shows %s", k)
		}
	}
}

func TestHelpAndBadFlagAreErrors(t *testing.T) {
	if _, err := load(t, []string{"-h"}, env()); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h: %v", err)
	}
	if _, err := load(t, []string{"-nope"}, env()); err == nil {
		t.Fatal("unknown flag accepted")
	}
}

func TestDBPathFromEnv(t *testing.T) {
	if DBPathFromEnv(env()) != "data/lifeops.db" || DBPathFromEnv(env("DB_PATH", " /x/y.db ")) != "/x/y.db" {
		t.Fatal("DB_PATH default")
	}
}

// GYST-131: the n8n settings go through config.Load like the other secrets.
func TestN8NSettings(t *testing.T) {
	good := strings.Repeat("n8n-fict-", 5)
	fs := files(map[string]string{"/run/secrets/n8n": good + "\n"})

	c, err := load(t, nil, env("GYST_N8N_EVENT_TOKEN", good, "GYST_N8N_WORKFLOWS", "wf_a:A", "GYST_N8N_URL", "https://n8n.example.test"))
	if err != nil || c.N8NEventToken != good || c.N8NWorkflows != "wf_a:A" || c.N8NURL != "https://n8n.example.test" || !ValidN8NToken(c.N8NEventToken) {
		t.Fatalf("env: %+v %v", c, err)
	}
	c, err = Load(nil, env("GYST_N8N_EVENT_TOKEN_FILE", "/run/secrets/n8n"), fs)
	if err != nil || c.N8NEventToken != good {
		t.Fatalf("file: %q %v", c.N8NEventToken, err)
	}
	if _, err := Load(nil, env("GYST_N8N_EVENT_TOKEN", good, "GYST_N8N_EVENT_TOKEN_FILE", "/run/secrets/n8n"), fs); err == nil || !strings.Contains(err.Error(), "GYST_N8N_EVENT_TOKEN") {
		t.Fatalf("both set: %v", err)
	}

	// Empty, short and whitespace tokens load (the endpoint answers 503) and
	// are never valid; the summary says which without echoing the value.
	for name, token := range map[string]string{"empty": "", "short": strings.Repeat("s", 31), "space": good + " x", "tab": good + "\t", "inner newline": good + "\nx"} {
		c, err := load(t, nil, env("GYST_N8N_EVENT_TOKEN", token))
		if err != nil || ValidN8NToken(c.N8NEventToken) {
			t.Errorf("%s: valid=%v err=%v", name, ValidN8NToken(c.N8NEventToken), err)
		}
		text := strings.Join(c.Summary(), "\n")
		if token != "" && strings.Contains(text, token) {
			t.Errorf("%s: summary shows the token", name)
		}
		want := "GYST_N8N_EVENT_TOKEN: NOT CONFIGURED"
		if token != "" {
			want = "GYST_N8N_EVENT_TOKEN: INVALID"
		}
		if !strings.Contains(text, want) {
			t.Errorf("%s: summary lacks %q:\n%s", name, want, text)
		}
	}
	if !ValidN8NToken(strings.Repeat("a", 32)) || ValidN8NToken(strings.Repeat("a", 31)) {
		t.Error("the minimum is 32 bytes")
	}
}

func TestN8NTokenIsRedactedInSummaryAndFormatting(t *testing.T) {
	token := strings.Repeat("n8n-secret-fictional-", 2)
	c, err := load(t, nil, env("GYST_N8N_EVENT_TOKEN", token, "GYST_N8N_WORKFLOWS", "wf_a:A"))
	if err != nil {
		t.Fatal(err)
	}
	out := strings.Join(c.Summary(), "\n") + c.String() + fmt.Sprintf("%v %+v %#v", c, c, c)
	if strings.Contains(out, token) {
		t.Fatal("the n8n token leaked")
	}
	if !strings.Contains(out, "GYST_N8N_EVENT_TOKEN: CONFIGURED") || !strings.Contains(out, "GYST_N8N_WORKFLOWS: CONFIGURED") {
		t.Fatalf("states missing:\n%s", out)
	}
}

// GYST-291: the OAuth base URL is https with a host, no user info, no path, no
// query; the Zoho region is ca. The error names the variable, never the value.
func TestOAuthBaseURLAndZohoRegion(t *testing.T) {
	c, err := load(t, nil, env("GYST_OAUTH_BASE_URL", " https://box.tail1234.ts.net:3443 "))
	if err != nil || c.OAuthBaseURL != "https://box.tail1234.ts.net:3443" || c.ZohoRegion != "ca" {
		t.Fatalf("good URL: %+v %v", c, err)
	}
	// A trailing slash is dropped on read, so the callback never has "//".
	if c, err := load(t, nil, env("GYST_OAUTH_BASE_URL", "https://box.tail1234.ts.net:3443/")); err != nil || c.OAuthBaseURL != "https://box.tail1234.ts.net:3443" {
		t.Fatalf("trailing slash: %+v %v", c, err)
	}
	if _, err := load(t, nil, env("GYST_OAUTH_BASE_URL", "https://box.tail1234.ts.net//")); err == nil {
		t.Error("two trailing slashes were accepted")
	}
	if c, err := load(t, nil, env()); err != nil || c.OAuthBaseURL != "" || c.ZohoRegion != "ca" {
		t.Fatalf("unset: %+v %v", c, err)
	}
	for _, bad := range []string{"http://box.tail1234.ts.net", "https://", "https://user:pw-fictional@box.ts.net", "https://box.ts.net/path", "https://box.ts.net?x=1", "https://box.ts.net#f", "box.ts.net"} {
		_, err := load(t, nil, env("GYST_OAUTH_BASE_URL", bad))
		if err == nil || !strings.Contains(err.Error(), "GYST_OAUTH_BASE_URL") || strings.Contains(err.Error(), "pw-fictional") || strings.Contains(err.Error(), bad) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := load(t, nil, env("GYST_ZOHO_REGION", "eu")); err == nil || !strings.Contains(err.Error(), "GYST_ZOHO_REGION") {
		t.Errorf("region eu: %v", err)
	}
	if c, err := load(t, nil, env("GYST_ZOHO_REGION", " CA ")); err != nil || c.ZohoRegion != "ca" {
		t.Errorf("region CA: %+v %v", c, err)
	}
}

// GYST-230: GYST_RECOVERY_ADDR and GYST_TAILNET_IP matter only with sign-in off.
func TestRecoverySettings(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	load := func(kv ...string) (Config, error) { return Load(nil, env(kv...), noFiles) }

	// Sign-in off: defaults, and named errors.
	c, err := load("GYST_AUTH_DISABLED", "1")
	if err != nil || c.RecoveryAddr != DefaultRecoveryAddr || c.TailnetIP != "" || len(c.RecoveryHosts()) != 0 {
		t.Fatalf("default: %+v %v", c, err)
	}
	c, err = load("GYST_AUTH_DISABLED", "1", "GYST_TAILNET_IP", "100.64.0.7")
	if err != nil || len(c.RecoveryHosts()) != 1 {
		t.Fatalf("tailnet: %+v %v", c, err)
	}
	for _, kv := range [][]string{
		{"GYST_AUTH_DISABLED", "1", "GYST_RECOVERY_ADDR", "8082"},
		{"GYST_AUTH_DISABLED", "1", "GYST_TAILNET_IP", "192.0.2.7"},
		{"GYST_AUTH_DISABLED", "1", "GYST_TAILNET_IP", "100.64.0.7,100.64.0.8"},
	} {
		if _, err := load(kv...); err == nil {
			t.Errorf("%v: loaded, want a named error", kv)
		}
	}
	// Sign-in on: no value of either changes start-up.
	for _, kv := range [][]string{
		nil,
		{"GYST_TAILNET_IP", ""},
		{"GYST_TAILNET_IP", "not-an-ip"},
		{"GYST_RECOVERY_ADDR", "8082"},
		{"GYST_RECOVERY_ADDR", "8082", "GYST_TAILNET_IP", "192.0.2.7"},
	} {
		c, err := load(kv...)
		if err != nil || c.RecoveryAddr != "" || c.TailnetIP != "" {
			t.Errorf("sign-in on %v: %+v %v", kv, c, err)
		}
	}
}
