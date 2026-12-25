// Package config is the only place that reads command-line flags and the
// process environment (GYST-VN-072). Everything else receives a Config.
//
// Load is pure: the environment and the file reader are injected, so tests
// never touch the process environment. Secrets are never printed; Summary
// shows them only as CONFIGURED or NOT CONFIGURED, and no error produced here
// contains a secret value or the content of a secret file.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode"

	"lifeops-tracker/internal/clock"
)

const (
	DefaultPort   = 8080
	DefaultAddr   = ":8080"
	DefaultDBPath = "data/lifeops.db"
)

// HealthAI selects the Health Coach provider (HEALTH_AI_PROVIDER,
// ANTHROPIC_API_KEY, OPENAI_API_KEY, HEALTH_AI_MODEL). Keys are never rendered
// or logged.
type HealthAI struct {
	Provider     string
	AnthropicKey string
	OpenAIKey    string
	Model        string
	// VisionModel is the photo-analysis model (HEALTH_AI_VISION_MODEL); empty
	// keeps the provider default.
	VisionModel string
}

// EnvManaged reports whether the server environment configures the AI
// provider at all. Then Settings -> AI provider is read-only.
func (h HealthAI) EnvManaged() bool {
	return strings.TrimSpace(h.Provider) != "" || h.AnthropicKey != "" || h.OpenAIKey != ""
}

// Push is the VAPID trio for web push. All three set, or all three empty.
type Push struct{ PublicKey, PrivateKey, Subscriber string }

// Configured reports whether web push can send.
func (p Push) Configured() bool {
	return p.PublicKey != "" && p.PrivateKey != "" && p.Subscriber != ""
}

// display is Configured for the summary: whitespace-only values do not count.
func (p Push) display() bool {
	return has(p.PublicKey) && has(p.PrivateKey) && has(p.Subscriber)
}

// Providers are the credentials for external-link sync.
type Providers struct {
	GitHubToken string
	JiraEmail   string
	JiraToken   string
	JiraBaseURL string
	SlackToken  string
}

type Config struct {
	Addr          string
	DBPath        string
	MigrationsDir string
	// SyncMigrationsDir holds the migrations of data/sync.db (GYST-270, ADR 0002).
	// Empty means a "migrations_sync" folder beside MigrationsDir.
	SyncMigrationsDir string
	SeedPath          string
	TemplateDir       string
	StaticDir         string
	LoadSeed          bool
	// GeneratePasswordHash is the legacy -passwordhash flag.
	GeneratePasswordHash bool
	// Args holds positional arguments left after the flags. The server
	// ignores them as it always did; `lifeops config` rejects them.
	Args []string

	HevyAPIKey string
	// OAuthBaseURL (GYST_OAUTH_BASE_URL) is the tailnet HTTPS origin the Google
	// and Zoho callbacks return to (GYST-291, ADR 0017 section 3). Empty means
	// connect is refused. ZohoRegion (GYST_ZOHO_REGION, default "ca") picks
	// Zoho's data centre.
	OAuthBaseURL string
	ZohoRegion   string
	// HealthAI selects the Health Coach provider (Issue #64).
	HealthAI  HealthAI
	Push      Push
	Providers Providers

	// N8NEventToken, N8NWorkflows and N8NURL configure n8n event ingestion
	// (GYST-VN-110). The token is a secret (also NAME_FILE). An empty, short or
	// whitespace-bearing token does not fail startup: the endpoint answers 503.
	N8NEventToken string
	N8NWorkflows  string
	N8NURL        string

	// AllowPublicFeeds enables the plain .ics feed routes (session required). Default
	// false (production-safe); tokenized feeds are always available.
	AllowPublicFeeds bool
	HealthSyncToken  string
	// PasswordHash authenticates the web UI. Empty means nobody can sign in.
	PasswordHash string
	// AuthDisabled bypasses session enforcement entirely. Emergency use only.
	AuthDisabled bool
	// RecoveryAddr is the second listener that answers pages while sign-in is
	// off (GYST-230). TailnetIP (100.64.0.0/10) is the host's Tailscale address
	// the recovery publish is reached by; empty means loopback names only. Both
	// are read on every start but validated and used only when AuthDisabled, so
	// with sign-in on no value of either can change start-up.
	RecoveryAddr string
	TailnetIP    string
	// LabVoice (GYST_LAB_VOICE, exactly "1") turns on the VX-1 lab page
	// /lab/voice and its files under /static/lab/ (served from web/lab_static/) (GYST-293). Off by default.
	LabVoice bool
	// DevScripted is the raw GYST_DEV_SCRIPTED_SECRETARY value (GYST-339), kept
	// exactly as read so a plain build can refuse any non-empty value, including
	// "0" or whitespace. Only a -tags devscripted build accepts exactly "1".
	DevScripted string
	// BrowsercheckURL is GYST_BROWSERCHECK_ANTHROPIC_URL as read. Load reads it
	// only so a scripted build can refuse to start beside it (GYST-339); the
	// adapter and the meter read their own copy.
	BrowsercheckURL string
	// Timezone is the application timezone (GYST_TIMEZONE). Empty means the
	// clock package default. Every local calendar day is derived from it.
	Timezone string
	// Logger receives request, auth and provider lines (GYST-VN-015). Nil
	// means slog.Default().
	Logger *slog.Logger
}

// OS returns the real environment reader and file reader for production use.
func OS() (getenv func(string) string, readFile func(string) ([]byte, error)) {
	return os.Getenv, os.ReadFile
}

// DBPathFromEnv is the default database path: DB_PATH when set, else the
// built-in default. `lifeops backup -db` follows it.
func DBPathFromEnv(getenv func(string) string) string {
	if v := strings.TrimSpace(getenv("DB_PATH")); v != "" {
		return v
	}
	return DefaultDBPath
}

type loader struct {
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	errs     []error
}

func (l *loader) fail(format string, args ...any) {
	l.errs = append(l.errs, fmt.Errorf(format, args...))
}

// secret reads NAME or NAME_FILE. Both set, or an unreadable or empty file, is
// an error naming the variable; neither the value nor the file content is ever
// put in an error. One trailing newline is trimmed from file content.
func (l *loader) secret(name string) string {
	value := l.getenv(name)
	fileVar := name + "_FILE"
	path := strings.TrimSpace(l.getenv(fileVar))
	if path == "" {
		return value
	}
	if value != "" {
		l.fail("%s and %s are both set; set only one", name, fileVar)
		return ""
	}
	data, err := l.readFile(path)
	if err != nil {
		l.fail("%s: the file cannot be read", fileVar)
		return ""
	}
	text := string(data)
	text = strings.TrimSuffix(text, "\n")
	text = strings.TrimSuffix(text, "\r")
	if text == "" {
		l.fail("%s: the file is empty", fileVar)
		return ""
	}
	return text
}

func (l *loader) trimmedSecret(name string) string {
	return strings.TrimSpace(l.secret(name))
}

// DefaultRecoveryAddr is the recovery listener's bind when sign-in is off and
// GYST_RECOVERY_ADDR is unset: loopback only.
const DefaultRecoveryAddr = "127.0.0.1:8082"

var tailnetRange = netip.MustParsePrefix("100.64.0.0/10")

// RecoveryHosts are the Host names the recovery listener answers, besides the
// loopback names: the Tailscale address when one is set (GYST-230).
func (c Config) RecoveryHosts() []string {
	if c.TailnetIP == "" {
		return nil
	}
	return []string{c.TailnetIP}
}

// ErrPort is returned by ListenPort for a PORT outside 1 to 65535 or not a number.
var ErrPort = errors.New("PORT must be an integer from 1 to 65535")

// ListenPort is the one PORT rule, shared by Load (the -addr default) and the
// healthcheck target: unset or blank means DefaultPort; otherwise the trimmed
// value must be a decimal integer from 1 to 65535. It reads only PORT.
func ListenPort(getenv func(string) string) (int, error) {
	raw := strings.TrimSpace(getenv("PORT"))
	if raw == "" {
		return DefaultPort, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, ErrPort
	}
	return n, nil
}

// PasswordHashFlag is the legacy flag name the pre-Load scan looks for.
const PasswordHashFlag = "passwordhash"

// newFlagSet registers every server flag once, so Load and FlagKinds cannot
// disagree about which flags exist or whether they take a value.
func newFlagSet(c *Config, addrDefault, dbDefault string) *flag.FlagSet {
	fs := flag.NewFlagSet("lifeops", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.Addr, "addr", addrDefault, "HTTP listen address")
	fs.BoolVar(&c.GeneratePasswordHash, PasswordHashFlag, false, "generate a bcrypt password hash")
	fs.StringVar(&c.DBPath, "db", dbDefault, "SQLite database path")
	fs.StringVar(&c.MigrationsDir, "migrations", "migrations", "migrations directory")
	fs.StringVar(&c.SyncMigrationsDir, "sync-migrations", "migrations_sync", "sync database migrations directory")
	fs.StringVar(&c.SeedPath, "seed-file", "seeds/example.sql", "example seed data file")
	fs.StringVar(&c.TemplateDir, "templates", "web/templates", "HTML templates directory")
	fs.StringVar(&c.StaticDir, "static", "web/static", "static assets directory")
	fs.BoolVar(&c.LoadSeed, "seed", true, "load example seed data when the database is empty")
	return fs
}

// FlagKinds lists the server flags from the same registration Load uses: name
// to whether the flag is a boolean (takes no separate value). It reads nothing
// from the environment.
func FlagKinds() map[string]bool {
	var c Config
	kinds := map[string]bool{}
	newFlagSet(&c, DefaultAddr, DefaultDBPath).VisitAll(func(f *flag.Flag) {
		b, ok := f.Value.(interface{ IsBoolFlag() bool })
		kinds[f.Name] = ok && b.IsBoolFlag()
	})
	return kinds
}

// Load parses the server flags in args (without the program name) and reads
// the environment. Flag defaults come from the environment where it supplies
// one (PORT for -addr, DB_PATH for -db); an explicit flag wins. Every
// validation failure is returned together, each naming its variable.
func Load(args []string, getenv func(string) string, readFile func(string) ([]byte, error)) (Config, error) {
	l := &loader{getenv: getenv, readFile: readFile}

	addrDefault := DefaultAddr
	if port, err := ListenPort(getenv); err != nil {
		l.fail("PORT must be an integer from 1 to 65535")
	} else {
		addrDefault = ":" + strconv.Itoa(port)
	}

	var c Config
	fs := newFlagSet(&c, addrDefault, DBPathFromEnv(getenv))
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}
	c.Args = fs.Args()

	// ParseBool treats an unset or invalid value as false.
	c.AllowPublicFeeds, _ = strconv.ParseBool(getenv("ALLOW_PUBLIC_CALENDAR_FEEDS"))
	c.AuthDisabled = getenv("GYST_AUTH_DISABLED") == "1"
	recoveryAddr := strings.TrimSpace(getenv("GYST_RECOVERY_ADDR"))
	tailnetIP := strings.TrimSpace(getenv("GYST_TAILNET_IP"))
	if c.AuthDisabled {
		if recoveryAddr == "" {
			recoveryAddr = DefaultRecoveryAddr
		}
		if _, _, err := net.SplitHostPort(recoveryAddr); err != nil {
			return Config{}, errors.New("GYST_RECOVERY_ADDR must be host:port")
		}
		if tailnetIP != "" {
			ip, err := netip.ParseAddr(tailnetIP)
			if err != nil || !ip.Is4() || !tailnetRange.Contains(ip) {
				return Config{}, errors.New("GYST_TAILNET_IP must be one Tailscale IPv4 address in 100.64.0.0/10")
			}
		}
		c.RecoveryAddr, c.TailnetIP = recoveryAddr, tailnetIP
	}
	c.LabVoice = getenv("GYST_LAB_VOICE") == "1"
	c.Timezone = getenv("GYST_TIMEZONE")
	c.DevScripted = getenv(DevScriptedEnv)
	c.BrowsercheckURL = getenv(browsercheckEnv)

	c.HevyAPIKey = l.secret("HEVY_API_KEY")
	c.HealthAI = HealthAI{
		Provider:     getenv("HEALTH_AI_PROVIDER"),
		AnthropicKey: l.secret("ANTHROPIC_API_KEY"),
		OpenAIKey:    l.secret("OPENAI_API_KEY"),
		Model:        getenv("HEALTH_AI_MODEL"),
		VisionModel:  getenv("HEALTH_AI_VISION_MODEL"),
	}
	c.HealthSyncToken = l.secret("GYST_HEALTH_SYNC_TOKEN")
	c.PasswordHash = l.secret("GYST_PASSWORD_HASH")
	c.N8NEventToken = l.secret("GYST_N8N_EVENT_TOKEN")
	c.N8NWorkflows = getenv("GYST_N8N_WORKFLOWS")
	c.N8NURL = getenv("GYST_N8N_URL")
	c.Push = Push{
		PublicKey:  l.trimmedSecret("VAPID_PUBLIC_KEY"),
		PrivateKey: l.trimmedSecret("VAPID_PRIVATE_KEY"),
		Subscriber: strings.TrimSpace(getenv("VAPID_SUBSCRIBER")),
	}
	c.Providers = Providers{
		GitHubToken: l.trimmedSecret("GITHUB_TOKEN"),
		JiraEmail:   strings.TrimSpace(getenv("JIRA_EMAIL")),
		JiraToken:   l.trimmedSecret("JIRA_API_TOKEN"),
		JiraBaseURL: strings.TrimSpace(getenv("JIRA_BASE_URL")),
		SlackToken:  l.trimmedSecret("SLACK_BOT_TOKEN"),
	}

	// A trailing "/" is accepted and dropped: the callback is base + path, and a
	// kept slash would give "//integrations/..." that Google refuses (GYST-291).
	c.OAuthBaseURL = strings.TrimSpace(getenv("GYST_OAUTH_BASE_URL"))
	c.ZohoRegion = strings.ToLower(strings.TrimSpace(getenv("GYST_ZOHO_REGION")))
	if c.ZohoRegion == "" {
		c.ZohoRegion = "ca"
	}

	l.validate(c)
	// Validated, so at most one trailing "/": drop it (the callback is base + path).
	c.OAuthBaseURL = strings.TrimSuffix(c.OAuthBaseURL, "/")
	if len(l.errs) > 0 {
		return Config{}, errors.Join(l.errs...)
	}
	return c, nil
}

func (l *loader) validate(c Config) {
	// The timezone is checked here and again by app.New before the database
	// opens, so an invalid zone can never reach a migration.
	if _, err := clock.Load(c.Timezone); err != nil {
		l.errs = append(l.errs, err)
	}
	l.validateDevScripted(c)
	// A bad base URL stops start: a callback built from it would send the
	// provider's code to the wrong place. The error names the variable, never
	// its value.
	if c.OAuthBaseURL != "" && !validOAuthBaseURL(c.OAuthBaseURL) {
		l.fail("GYST_OAUTH_BASE_URL must be an https URL with a host, no user info, no path, no query")
	}
	if c.ZohoRegion != "ca" {
		l.fail("GYST_ZOHO_REGION must be ca")
	}
	l.pair([]string{"VAPID_PUBLIC_KEY", "VAPID_PRIVATE_KEY", "VAPID_SUBSCRIBER"},
		[]bool{c.Push.PublicKey != "", c.Push.PrivateKey != "", c.Push.Subscriber != ""})
	l.pair([]string{"JIRA_EMAIL", "JIRA_API_TOKEN"},
		[]bool{c.Providers.JiraEmail != "", c.Providers.JiraToken != ""})
}

// pair requires the named variables to be all set or all empty.
func (l *loader) pair(names []string, set []bool) {
	var have, missing []string
	for i, name := range names {
		if set[i] {
			have = append(have, name)
		} else {
			missing = append(missing, name)
		}
	}
	if len(have) > 0 && len(missing) > 0 {
		l.fail("%s must be all set or all empty: %s set, %s missing",
			strings.Join(names, ", "), strings.Join(have, ", "), strings.Join(missing, ", "))
	}
}

// MinN8NTokenBytes is the shortest accepted n8n event token.
const MinN8NTokenBytes = 32

// ValidN8NToken reports whether token may authenticate n8n events: at least 32
// bytes and no whitespace (whitespace can never match a bearer header, so it
// would answer 401 forever instead of naming the misconfiguration).
func ValidN8NToken(token string) bool {
	return len(token) >= MinN8NTokenBytes && !strings.ContainsFunc(token, unicode.IsSpace)
}

func n8nTokenState(token string) string {
	switch {
	case !has(token):
		return "NOT CONFIGURED"
	case !ValidN8NToken(token):
		return "INVALID, endpoint off (too short or contains whitespace)"
	}
	return "CONFIGURED"
}

// has reports whether a setting holds anything but whitespace. It is for the
// displayed state only; the loaded bytes are never changed by it.
func has(s string) bool { return strings.TrimSpace(s) != "" }

func state(set bool) string {
	if set {
		return "CONFIGURED"
	}
	return "NOT CONFIGURED"
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// Summary is the startup report: secrets as CONFIGURED / NOT CONFIGURED only,
// everything else as its value. It never contains a secret.
func (c Config) Summary() []string {
	zone := c.Timezone
	if loc, err := clock.Load(c.Timezone); err == nil {
		zone = loc.String()
	}
	aiProvider := strings.TrimSpace(c.HealthAI.Provider)
	if aiProvider == "" {
		aiProvider = "none"
	}
	aiModel := c.HealthAI.Model
	if aiModel == "" {
		aiModel = "default"
	}
	aiVisionModel := c.HealthAI.VisionModel
	if aiVisionModel == "" {
		aiVisionModel = "default"
	}
	return []string{
		"GYST_TIMEZONE: " + zone,
		"addr: " + c.Addr,
		"db: " + c.DBPath,
		"migrations: " + c.MigrationsDir,
		"templates: " + c.TemplateDir,
		"static: " + c.StaticDir,
		"seed on empty database: " + onOff(c.LoadSeed),
		"ALLOW_PUBLIC_CALENDAR_FEEDS: " + onOff(c.AllowPublicFeeds),
		"GYST_AUTH_DISABLED: " + onOff(c.AuthDisabled),
		"recovery listener: " + recoverySummary(c),
		"GYST_LAB_VOICE: " + onOff(c.LabVoice),
		DevScriptedEnv + ": " + onOff(c.DevScriptedOn()),
		"HEALTH_AI_PROVIDER: " + aiProvider,
		"HEALTH_AI_MODEL: " + aiModel,
		"HEALTH_AI_VISION_MODEL: " + aiVisionModel,
		"GYST_PASSWORD_HASH: " + state(has(c.PasswordHash)),
		"GYST_HEALTH_SYNC_TOKEN: " + state(has(c.HealthSyncToken)),
		"GYST_N8N_EVENT_TOKEN: " + n8nTokenState(c.N8NEventToken),
		"GYST_N8N_WORKFLOWS: " + state(strings.TrimSpace(c.N8NWorkflows) != ""),
		"GYST_N8N_URL: " + state(strings.TrimSpace(c.N8NURL) != ""),
		"HEVY_API_KEY: " + state(has(c.HevyAPIKey)),
		"ANTHROPIC_API_KEY: " + state(has(c.HealthAI.AnthropicKey)),
		"OPENAI_API_KEY: " + state(has(c.HealthAI.OpenAIKey)),
		"VAPID (web push): " + state(c.Push.display()),
		"GITHUB_TOKEN: " + state(has(c.Providers.GitHubToken)),
		"JIRA (email, token): " + state(has(c.Providers.JiraEmail) && has(c.Providers.JiraToken)),
		"JIRA_BASE_URL: " + state(has(c.Providers.JiraBaseURL)),
		"JIRA sync: " + c.jiraSyncState(),
		"SLACK_BOT_TOKEN: " + state(has(c.Providers.SlackToken)),
		"GYST_OAUTH_BASE_URL: " + state(has(c.OAuthBaseURL)),
	}
}

// jiraSyncState names the Jira outcome. Credentials without a usable https
// base URL leave sync off; that is reported, never a start-up failure.
func (c Config) jiraSyncState() string {
	p := c.Providers
	switch {
	case !has(p.JiraEmail) && !has(p.JiraToken):
		return "off (not configured)"
	case !validJiraBaseURL(p.JiraBaseURL):
		return "INCOMPLETE, sync off (JIRA_BASE_URL is missing or not a valid https URL)"
	default:
		return "on"
	}
}

func validJiraBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

// validOAuthBaseURL: scheme https, a host (a port is allowed), no user info,
// no path beyond "/", no query, no fragment (GYST-291; ADR 0017 section 3).
func validOAuthBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return false
	}
	return (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery && u.Opaque == ""
}

func recoverySummary(c Config) string {
	if !c.AuthDisabled {
		return "off"
	}
	if c.TailnetIP == "" {
		return c.RecoveryAddr + " (loopback names only; tailnet off)"
	}
	return c.RecoveryAddr + " (loopback and tailnet)"
}
