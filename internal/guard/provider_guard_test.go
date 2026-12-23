// Package guard holds repository-wide guard tests. This one keeps every AI
// send behind the spend meter (GYST-199, Issue #348): it walks the syntax of
// every production Go file under cmd, internal and scripts, plus the root
// main.go, and fails on anything the
// exact lists below do not name.
package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const mod = "lifeops-tracker/internal/"

// httpUse is a name from net/http that makes or configures an outgoing call.
var httpUse = map[string]bool{
	"Get": true, "Post": true, "PostForm": true, "Head": true,
	"NewRequest": true, "NewRequestWithContext": true,
	"DefaultClient": true, "DefaultTransport": true, "Client": true, "Transport": true,
}

// Files that may make or configure an outgoing HTTP call. Everything else is a
// violation, so a new outbound call needs a line here and a reason in review.
var httpAllowed = map[string]bool{
	"internal/providers/hevy/hevy.go":          true,
	"internal/services/providers/github.go":    true,
	"internal/services/providers/jira.go":      true,
	"internal/services/providers/slack.go":     true,
	"internal/services/providers/providers.go": true,
	"internal/app/healthcheck_cmd.go":          true,
	"internal/healthcoach/anthropic.go":        true,
	"internal/healthcoach/openai.go":           true,
	"internal/spendmeter/meter.go":             true, // the meter's own Next, http.DefaultTransport
	"internal/services/scoped_transport.go":    true, // GYST-201 K2: the scoped client of integrations, no redirects
	// GYST-291 C1a: the OAuth token client (POST to the registry's one token URL, no redirects,
	// 15 s, 1 MiB) and the identity read through the scoped client.
	"internal/services/oauth_exchange.go": true,
	// GYST-270: the primary-calendar events reader, on the scoped client it is given (GET only;
	// the profile allows one path and seven query keys, and the reader holds no credential).
	"internal/providers/google/calendar.go": true,
	// GYST-325: the Zoho Mail send transport, the first outbound write to a provider. It holds no
	// credential and builds only two requests (GET accounts, one POST); the scoped client it is
	// given allows exactly those and its package is banned from the Secretary, assistant and approvals.
	// Protected control changed.
	"internal/providers/zohosend/send.go": true,
	// GYST-308: the Zoho mail reader, on the scoped client it is given (GET only; the profile allows
	// three paths and four query keys, and the reader holds no credential and sends nothing).
	"internal/providers/zoho/mail.go": true,
	// GYST-200 J4: the job engine's web push adapter (an http.Client with no redirects and a 10 s
	// timeout, an httptrace). Not wired into the app yet (R1 A). Protected control changed.
	"internal/services/jobs_push.go": true,
}

// Provider SDK import prefixes and the only files that may import them.
var sdkPrefixes = []string{"github.com/anthropics/anthropic-sdk-go", "github.com/openai/openai-go"}
var sdkAllowed = map[string]bool{
	"internal/healthcoach/anthropic.go":        true,
	"internal/healthcoach/anthropic_vision.go": true,
}

// Web push has its own sender and is not an AI call.
const webpushImport = "github.com/SherClockHolmes/webpush-go"

var webpushAllowed = map[string]bool{
	"internal/services/push.go": true,
	"cmd/vapid/main.go":         true,
	// GYST-200 J4: the job engine's push adapter sends the same payload as push.go. Protected control changed.
	"internal/services/jobs_push.go": true,
}

// Adapter constructors and the meter itself may be built only here.
var constructorSites = map[string]map[string]bool{
	"NewAnthropic": {"internal/app/app.go": true, "internal/handlers/ai_settings.go": true},
	"NewOpenAI":    {"internal/app/app.go": true, "internal/handlers/ai_settings.go": true},
	"Meter": {
		"internal/app/app.go": true,
		// GYST-339: the dev-only scripted Secretary builds its own meter on the
		// real ledger and gate, with the in-process transport as its only send.
		// The plain file only names the type in a signature and builds nothing.
		"internal/app/devscripted_on.go":  true,
		"internal/app/devscripted_off.go": true,
	},
}

// The essential-alert code: it must work with AI broken, so it may not import
// the meter or the coach.
func isAlertFile(rel string) bool {
	base := filepath.Base(rel)
	if filepath.Dir(rel) != "internal/services" {
		return false
	}
	return base == "push.go" || strings.HasPrefix(base, "attention")
}

var alertBanned = []string{mod + "spendmeter", mod + "healthcoach"}

// Imports no production file may use: they open raw connections or processes,
// which would reach a provider without the meter. Any alias is resolved by path.
var bannedImports = map[string]string{
	"os/exec":           "starts a process",
	"net/http/httputil": "builds a reverse proxy or raw dump client",
}

// rawDial names the calls that open a socket directly, by import path.
var rawDial = map[string]map[string]bool{
	"net":        {"Dial": true, "DialTimeout": true, "Dialer": true, "DialTCP": true, "DialUDP": true},
	"crypto/tls": {"Dial": true, "DialWithDialer": true, "Dialer": true},
}

// localName is the name a file uses for an import: the alias when there is one,
// else the last path element (a trailing /vN is skipped).
func localName(path, alias string) string {
	if alias != "" {
		return alias
	}
	parts := strings.Split(path, "/")
	last := parts[len(parts)-1]
	if len(parts) > 1 && len(last) > 1 && last[0] == 'v' && strings.Trim(last[1:], "0123456789") == "" {
		last = parts[len(parts)-2]
	}
	return last
}

// violations lists what is wrong with one file. rel is slash-separated and
// relative to the repository root.
func violations(rel string, src []byte) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, 0)
	if err != nil {
		return []string{rel + ": does not parse: " + err.Error()}
	}
	var out []string
	// byName maps a local package name to its import path, aliases resolved.
	byName := map[string]string{}
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name := ""
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." {
			out = append(out, rel+": dot-imports "+path)
		}
		byName[localName(path, name)] = path
		switch {
		case path == webpushImport && !webpushAllowed[rel]:
			out = append(out, rel+": imports web push outside services/push.go")
		}
		if why, bad := bannedImports[path]; bad {
			out = append(out, rel+": imports "+path+" ("+why+")")
		}
		for _, p := range sdkPrefixes {
			if strings.HasPrefix(path, p) && !sdkAllowed[rel] {
				out = append(out, rel+": imports a provider SDK ("+path+")")
			}
		}
		if isAlertFile(rel) {
			for _, b := range alertBanned {
				if path == b {
					out = append(out, rel+": essential-alert code imports "+path)
				}
			}
		}
	}
	// In services and handlers (not the link providers) no plain request may
	// be built and no client may Do one; a request goes through the meter.
	if strings.HasPrefix(rel, "internal/handlers/") || (strings.HasPrefix(rel, "internal/services/") && !strings.HasPrefix(rel, "internal/services/providers/")) {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if sel, ok := x.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Request" {
					if id, ok := sel.X.(*ast.Ident); ok && byName[id.Name] == "net/http" {
						out = append(out, rel+": builds a plain http.Request")
					}
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Do" && len(x.Args) == 1 {
					if _, isFn := x.Args[0].(*ast.FuncLit); !isFn {
						out = append(out, rel+": calls .Do on a client outside the meter")
					}
				}
			}
			return true
		})
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		path := byName[id.Name]
		if path == "net/http" && httpUse[sel.Sel.Name] && !httpAllowed[rel] {
			out = append(out, rel+": uses http."+sel.Sel.Name+" outside the allowed files")
		}
		if path == mod+"services/providers" && sel.Sel.Name == "ClientWith" && rel != "internal/services/provider_sync.go" {
			out = append(out, rel+": calls providers.ClientWith outside provider_sync.go")
		}
		if names, ok := rawDial[path]; ok && names[sel.Sel.Name] {
			out = append(out, rel+": opens a socket with "+path+"."+sel.Sel.Name)
		}
		if sites, ok := constructorSites[sel.Sel.Name]; ok && (path == mod+"healthcoach" || path == mod+"spendmeter") && !sites[rel] {
			out = append(out, rel+": builds "+id.Name+"."+sel.Sel.Name+" outside its call sites")
		}
		return true
	})
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// guardedGoFiles lists, as slash paths relative to root, every production Go
// file the guard covers: all of cmd, internal and scripts, plus the module
// root's own main.go.
func guardedGoFiles(root string) ([]string, error) {
	var out []string
	for _, dir := range []string{"cmd", "internal", "scripts"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) && p == filepath.Join(root, dir) {
					return nil
				}
				return err
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(filepath.Join(root, "main.go")); err == nil {
		out = append(out, "main.go")
	}
	return out, nil
}

// The walk reaches scripts/ and the root main.go, and a violation planted in
// either is reported.
func TestWalkCoversScriptsAndRootMain(t *testing.T) {
	root := t.TempDir()
	bad := "package main\nimport \"net/http\"\nfunc main() { http.Get(\"https://x.invalid\") }\n"
	for rel, src := range map[string]string{
		"main.go":                  bad,
		"scripts/ops/tool/main.go": bad,
		"cmd/a/main.go":            "package main\nfunc main() {}\n",
		"internal/x/x.go":          "package x\n",
		"internal/x/x_test.go":     bad,
	} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rels, err := guardedGoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(rels)
	want := "cmd/a/main.go internal/x/x.go main.go scripts/ops/tool/main.go"
	if got := strings.Join(rels, " "); got != want {
		t.Fatalf("walk covers %q, want %q", got, want)
	}
	for _, rel := range []string{"main.go", "scripts/ops/tool/main.go"} {
		src, _ := readFile(filepath.Join(root, filepath.FromSlash(rel)))
		if len(violations(rel, src)) == 0 {
			t.Errorf("%s: planted violation not caught", rel)
		}
	}
}

// The real tree has no violation, and every listed file still exists, so a
// file that leaves a list cannot keep its permission silently.
func TestEveryAICallLeavesThroughTheMeter(t *testing.T) {
	root := repoRoot(t)
	seen := map[string]bool{}
	var problems []string
	rels, err := guardedGoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range rels {
		seen[rel] = true
		src, rerr := readFile(filepath.Join(root, filepath.FromSlash(rel)))
		if rerr != nil {
			t.Fatal(rerr)
		}
		problems = append(problems, violations(rel, src)...)
	}
	lists := []map[string]bool{httpAllowed, sdkAllowed, webpushAllowed}
	for _, sites := range constructorSites {
		lists = append(lists, sites)
	}
	for _, l := range lists {
		for rel := range l {
			if !seen[rel] {
				problems = append(problems, rel+": on an allowlist but not in the tree")
			}
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

// Each planted case must be caught; this keeps the guard honest.
func TestGuardCatchesPlantedViolations(t *testing.T) {
	cases := []struct {
		name string
		rel  string
		src  string
	}{
		{"http.Get", "internal/services/x.go", `package services
import "net/http"
func f() { http.Get("https://example.invalid") }`},
		{"http.Client", "internal/handlers/x.go", `package handlers
import "net/http"
var c = &http.Client{}`},
		{"http.NewRequest", "internal/services/x.go", `package services
import "net/http"
func f() { http.NewRequest("POST", "https://api.anthropic.com/v1/messages", nil) }`},
		{"aliased net/http", "internal/services/x.go", `package services
import h "net/http"
func f() { h.Post("https://x.invalid", "", nil) }`},
		{"anthropic SDK import", "internal/services/x.go", `package services
import _ "github.com/anthropics/anthropic-sdk-go"`},
		{"openai SDK import", "internal/services/x.go", `package services
import _ "github.com/openai/openai-go/v2"`},
		{"anthropic.NewClient style import in a new adapter", "internal/healthcoach/new_adapter.go", `package healthcoach
import "github.com/anthropics/anthropic-sdk-go/option"
var _ = option.WithAPIKey`},
		{"new adapter built elsewhere", "internal/services/x.go", `package services
import "lifeops-tracker/internal/healthcoach"
func f() { healthcoach.NewAnthropic("k", "", nil) }`},
		{"meter built elsewhere", "internal/handlers/x.go", `package handlers
import "lifeops-tracker/internal/spendmeter"
var m = &spendmeter.Meter{}`},
		{"push.go imports the meter", "internal/services/push.go", `package services
import "lifeops-tracker/internal/spendmeter"
var _ = spendmeter.Unwired`},
		{"push.go imports healthcoach", "internal/services/push.go", `package services
import "lifeops-tracker/internal/healthcoach"
var _ = healthcoach.ErrBusy`},
		{"attention producer imports healthcoach", "internal/services/attention_sources.go", `package services
import "lifeops-tracker/internal/healthcoach"
var _ = healthcoach.ErrBusy`},
		{"aliased healthcoach constructor", "internal/services/x.go", `package services
import hc "lifeops-tracker/internal/healthcoach"
func f() { hc.NewAnthropic("k", "", nil) }`},
		{"aliased spendmeter Meter", "internal/handlers/x.go", `package handlers
import sm "lifeops-tracker/internal/spendmeter"
var m = &sm.Meter{}`},
		{"net.Dial", "internal/services/x.go", `package services
import "net"
func f() { net.Dial("tcp", "api.anthropic.com:443") }`},
		{"aliased net.DialTimeout", "internal/services/x.go", `package services
import n "net"
func f() { n.DialTimeout("tcp", "x:1", 0) }`},
		{"tls.Dial", "internal/services/x.go", `package services
import "crypto/tls"
func f() { tls.Dial("tcp", "api.anthropic.com:443", nil) }`},
		{"aliased tls.Dial", "internal/services/x.go", `package services
import t "crypto/tls"
func f() { t.Dial("tcp", "x:1", nil) }`},
		{"os/exec curl", "internal/services/x.go", `package services
import "os/exec"
func f() { exec.Command("curl", "https://api.anthropic.com").Run() }`},
		{"aliased os/exec", "internal/services/x.go", `package services
import sh "os/exec"
func f() { sh.Command("curl").Run() }`},
		{"httputil", "internal/services/x.go", `package services
import "net/http/httputil"
var _ = httputil.NewSingleHostReverseProxy`},
		{"aliased httputil", "internal/services/x.go", `package services
import hu "net/http/httputil"
var _ = hu.DumpRequest`},
		{"main.go opens a client", "main.go", `package main
import "net/http"
func main() { http.Get("https://api.anthropic.com") }`},
		{"scripts main uses os/exec", "scripts/tool/main.go", `package main
import "os/exec"
func main() { exec.Command("curl").Run() }`},
		{"cmd main dials", "cmd/tool/main.go", `package main
import "net"
func main() { net.Dial("tcp", "x:1") }`},
		{"plain http.Request built and sent with a provider client", "internal/services/x.go", `package services
import (
	"net/http"
	"net/url"
	"lifeops-tracker/internal/services/providers"
)
func f() {
	req := &http.Request{Method: "POST", URL: &url.URL{Scheme: "https", Host: "api.anthropic.com"}}
	providers.Client().Do(req)
}`},
		{"ClientWith used outside provider_sync", "internal/services/x.go", `package services
import (
	"net/http"
	"lifeops-tracker/internal/services/providers"
)
func f(rt http.RoundTripper) { providers.ClientWith(rt).Get("https://x.example") }`},
		{"Do alone in a handler", "internal/handlers/x.go", `package handlers
func f(c interface{ Do(any) }, req any) { c.Do(req) }`},
		{"web push outside push.go", "internal/services/other.go", `package services
import _ "github.com/SherClockHolmes/webpush-go"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := violations(c.rel, []byte(c.src)); len(got) == 0 {
				t.Fatal("the guard did not catch this")
			}
		})
	}
	// And an allowed use is not flagged.
	if got := violations("internal/app/app.go", []byte(`package app
import "lifeops-tracker/internal/healthcoach"
func f() { healthcoach.NewAnthropic("k", "", nil) }`)); len(got) != 0 {
		t.Fatalf("an allowed call site was flagged: %v", got)
	}
}

func readFile(p string) ([]byte, error) { return os.ReadFile(p) }
