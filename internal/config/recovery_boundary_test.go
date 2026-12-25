package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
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
	ports := regexp.MustCompile(`(?m)^[ \t]+- "([^"]*:\d+)"[ \t]*$`).FindAllStringSubmatch(app, -1)
	want := []string{
		`127.0.0.1:${GYST_RECOVERY_PORT:-18082}:8082`,
		`${GYST_TAILNET_IP:?Set GYST_TAILNET_IP to this host's Tailscale IPv4 address}:3444:8082`,
	}
	if len(ports) != len(want) {
		t.Fatalf("gyst-lifeops publishes %d ports, want %d", len(ports), len(want))
	}
	for i, p := range ports {
		if p[1] != want[i] {
			t.Errorf("port %d is %q, want %q", i, p[1], want[i])
		}
	}
	// The public address Jay chose: the recovery port is never published on every
	// interface. Checked on its own so the failure names the cause.
	published8082 := 0
	for _, p := range ports {
		if strings.HasSuffix(p[1], ":8082") {
			published8082++
		}
		if strings.HasPrefix(p[1], "0.0.0.0:") || strings.HasPrefix(p[1], "[::]:") || strings.HasPrefix(p[1], ":") {
			t.Errorf("recovery port published on every interface: %q", p[1])
		}
	}
	if published8082 != 2 {
		t.Errorf("8082 is published %d times, want 2 (loopback and tailnet)", published8082)
	}
	for _, bad := range []string{"0.0.0.0:", "[::]:"} {
		if strings.Contains(text, `"`+bad) {
			t.Errorf("compose publishes a port on %s", bad)
		}
	}

	caddy := serviceBlock(t, text, "caddy", "")
	cports := regexp.MustCompile(`(?m)^[ \t]+- "([^"]*:\d+)"[ \t]*$`).FindAllStringSubmatch(caddy, -1)
	if len(cports) != 1 || !strings.HasPrefix(cports[0][1], "${GYST_TAILNET_IP:?") || !strings.HasSuffix(cports[0][1], ":3443:443") {
		t.Errorf("caddy ports = %v, want only the tailnet 3443 bind", cports)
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
