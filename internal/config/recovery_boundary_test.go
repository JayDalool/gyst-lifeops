package config

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// GYST-230: the recovery listener is safe only because of where Docker lets it
// be reached from. These checks pin that shape in the files, so a change that
// widens it fails here and not in production.

func serviceBlock(t *testing.T, text, name, next string) string {
	t.Helper()
	start := strings.Index(text, "  "+name+":")
	if start < 0 {
		t.Fatalf("service %s not found", name)
	}
	end := len(text)
	if next != "" {
		end = strings.Index(text, "  "+next+":")
	}
	if end < start {
		t.Fatalf("service %s: bad block", name)
	}
	return text[start:end]
}

// composePort is one published port of a service, whatever form it was written in.
type composePort struct{ IP, Published, Target string }

func (p composePort) String() string {
	if p.IP == "" {
		return p.Published + ":" + p.Target
	}
	return p.IP + ":" + p.Published + ":" + p.Target
}

var composeVar = regexp.MustCompile(`\$\{[^}]*\}`)

// parsePortEntry reads the short form ("[IP:]HOST:CONTAINER[/proto]", quoted or
// not) and the long form (target, published, host_ip keys).
func parsePortEntry(entry any) (composePort, error) {
	switch e := entry.(type) {
	case map[string]any:
		p := composePort{Published: fmt.Sprint(e["published"]), Target: fmt.Sprint(e["target"])}
		if e["published"] == nil {
			p.Published = ""
		}
		if ip, ok := e["host_ip"].(string); ok {
			p.IP = ip
		}
		return p, nil
	case string, int:
		raw := fmt.Sprint(e)
		// ${VAR:-x} holds colons; swap each for a token while splitting.
		var vars []string
		tok := composeVar.ReplaceAllStringFunc(raw, func(m string) string {
			vars = append(vars, m)
			return fmt.Sprintf("@@%d@@", len(vars)-1)
		})
		tok = strings.SplitN(tok, "/", 2)[0]
		restore := func(s string) string {
			for i, v := range vars {
				s = strings.ReplaceAll(s, fmt.Sprintf("@@%d@@", i), v)
			}
			return s
		}
		i := strings.LastIndex(tok, ":")
		if i < 0 {
			return composePort{Target: restore(tok)}, nil
		}
		p := composePort{Target: restore(tok[i+1:])}
		rest := tok[:i]
		if j := strings.LastIndex(rest, ":"); j >= 0 {
			p.IP, p.Published = restore(rest[:j]), restore(rest[j+1:])
		} else {
			p.Published = restore(rest)
		}
		return p, nil
	}
	return composePort{}, fmt.Errorf("unsupported port entry %v", entry)
}

// composePorts parses the compose file as YAML so every way of writing a port
// (single-quoted, unquoted, long form) is seen.
func composePorts(t *testing.T, text, service string) []composePort {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Ports []any `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	svc, ok := doc.Services[service]
	if !ok {
		t.Fatalf("service %s not found", service)
	}
	var out []composePort
	for _, e := range svc.Ports {
		p, err := parsePortEntry(e)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// bindsEveryInterface is true for an empty host IP and for every spelling of
// the unspecified address. A literal list missed ::0, 0 and the long IPv6 zero
// form (GYST-345), so the address is parsed and not string-matched.
func bindsEveryInterface(ip string) bool {
	ip = strings.TrimSuffix(strings.TrimPrefix(ip, "["), "]")
	if ip == "" || ip == "0" {
		return true
	}
	a, err := netip.ParseAddr(ip)
	return err == nil && a.IsUnspecified()
}

// portProblems names every bind on all interfaces (no IP, 0.0.0.0, [::] or ::)
// and any count of 8082 publishes other than two.
func portProblems(ports []composePort) []string {
	var problems []string
	published8082 := 0
	for _, p := range ports {
		if p.Target == "8082" || p.Published == "8082" {
			published8082++
		}
		if bindsEveryInterface(p.IP) {
			problems = append(problems, fmt.Sprintf("port published on every interface: %q", p.String()))
		}
	}
	if published8082 != 0 && published8082 != 2 {
		problems = append(problems, fmt.Sprintf("8082 is published %d times, want 2 (loopback and tailnet)", published8082))
	}
	return problems
}

func TestPublicAddressCheckSeesEveryPortForm(t *testing.T) {
	head := "services:\n  gyst-lifeops:\n    ports:\n"
	for name, entry := range map[string]string{
		"single-quoted":        "      - '0.0.0.0:8082:8082'\n",
		"unquoted":             "      - 0.0.0.0:8082:8082\n",
		"unquoted no ip":       "      - 8082:8082\n",
		"bracketed any":        "      - '[::]:8082:8082'\n",
		"long form 0.0.0.0":    "      - target: 8082\n        published: \"8082\"\n        host_ip: 0.0.0.0\n",
		"long form [::]":       "      - target: 8082\n        published: 8082\n        host_ip: '[::]'\n",
		"long form no host_ip": "      - target: 8082\n        published: 8082\n",
		"double-quoted":        "      - \"0.0.0.0:8082:8082\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := portProblems(composePorts(t, head+entry, "gyst-lifeops")); len(got) == 0 {
				t.Errorf("%s: no problem reported", name)
			}
		})
	}
	for name, ip := range map[string]string{
		"::0":                   "'[::0]'",
		"bare zero":             "0",
		"long IPv6 zero":        "'[0:0:0:0:0:0:0:0]'",
		"long IPv6 zero (bare)": "'0:0:0:0:0:0:0:0'",
		"::":                    "'::'",
	} {
		t.Run("host_ip "+name, func(t *testing.T) {
			entry := "      - target: 8082\n        published: 8082\n        host_ip: " + ip + "\n"
			if got := portProblems(composePorts(t, head+entry, "gyst-lifeops")); len(got) == 0 {
				t.Errorf("host_ip %s: no problem reported", ip)
			}
		})
	}
	good := head + "      - '127.0.0.1:18082:8082'\n      - target: 8082\n        published: 3444\n        host_ip: 100.64.0.1\n"
	if got := portProblems(composePorts(t, good, "gyst-lifeops")); len(got) != 0 {
		t.Errorf("safe binds flagged: %v", got)
	}
}

func TestRecoveryBoundaryIsPinned(t *testing.T) {
	raw, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if regexp.MustCompile(`(?m)^\s*network_mode:`).MatchString(text) {
		t.Error("a service uses network_mode")
	}
	app := serviceBlock(t, text, "gyst-lifeops", "caddy")
	for _, banned := range []string{"expose:", "network_mode", "networks:"} {
		if strings.Contains(app, banned) {
			t.Errorf("gyst-lifeops uses %s", banned)
		}
	}
	ports := composePorts(t, text, "gyst-lifeops")
	want := []string{
		`127.0.0.1:${GYST_RECOVERY_PORT:-18082}:8082`,
		`${GYST_TAILNET_IP:?Set GYST_TAILNET_IP to this host's Tailscale IPv4 address}:3444:8082`,
	}
	if len(ports) != len(want) {
		t.Fatalf("gyst-lifeops publishes %d ports, want %d", len(ports), len(want))
	}
	for i, p := range ports {
		if p.String() != want[i] {
			t.Errorf("port %d is %q, want %q", i, p.String(), want[i])
		}
	}
	// The public address Jay chose: the recovery port is never published on every
	// interface. Checked on its own so the failure names the cause.
	for _, problem := range portProblems(ports) {
		t.Error(problem)
	}

	cports := composePorts(t, text, "caddy")
	if len(cports) != 1 || !strings.HasPrefix(cports[0].IP, "${GYST_TAILNET_IP:?") || cports[0].Published != "3443" || cports[0].Target != "443" {
		t.Errorf("caddy ports = %v, want only the tailnet 3443 bind", cports)
	}
	for _, problem := range portProblems(cports) {
		t.Error(problem)
	}
	if n := strings.Count(text, ":8082"); n != 3 { // two publishes and GYST_RECOVERY_ADDR=:8082
		t.Errorf("8082 appears %d times in compose, want 3", n)
	}

	caddyfile, err := os.ReadFile("../../Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	proxies := regexp.MustCompile(`(?m)^\s*reverse_proxy\s+(\S+)`).FindAllStringSubmatch(string(caddyfile), -1)
	if len(proxies) == 0 {
		t.Fatal("no reverse_proxy in the Caddyfile")
	}
	for _, p := range proxies {
		if p[1] != "gyst-lifeops:8080" {
			t.Errorf("Caddyfile proxies to %s; only gyst-lifeops:8080, never the recovery port", p[1])
		}
	}
}

// GYST-345: 8082 may be published only by gyst-lifeops. Every service of the
// compose file and of any override file next to it is checked, so a new service
// that publishes it in long form fails here.
func TestNoOtherServicePublishes8082(t *testing.T) {
	files, err := filepath.Glob("../../*compose*.y*ml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no compose files found: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct {
				Ports []any `yaml:"ports"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for name, svc := range doc.Services {
			if name == "gyst-lifeops" && filepath.Base(f) == "docker-compose.yml" {
				continue
			}
			for _, e := range svc.Ports {
				p, err := parsePortEntry(e)
				if err != nil {
					t.Fatal(err)
				}
				if p.Target == "8082" || p.Published == "8082" {
					t.Errorf("%s: service %s publishes 8082 (%q)", filepath.Base(f), name, p.String())
				}
			}
		}
	}
}

func TestOtherServiceCheckSeesLongForm(t *testing.T) {
	doc := "services:\n  extra:\n    ports:\n      - target: 8082\n        published: 8082\n        host_ip: 127.0.0.1\n"
	ports := composePorts(t, doc, "extra")
	if len(ports) != 1 || ports[0].Published != "8082" || ports[0].Target != "8082" {
		t.Errorf("long form not read: %v", ports)
	}
}
