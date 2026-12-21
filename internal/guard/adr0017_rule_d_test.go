package guard

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// GYST-291 C1a: ADR 0017 states rule (d) (no account address at rest) in
// section 2d, section 5 and the Scopes note, and its relative links resolve.
func TestADR0017StatesRuleDAndItsLinksResolve(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "adr", "0017-integrations-foundation.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, stale := range []string{
		"`display_label` is the account's address",
		"only the account id is kept, as `external_ref`",
		"the card's address comes from",
	} {
		if strings.Contains(text, stale) {
			t.Errorf("ADR 0017 still says %q", stale)
		}
	}
	for _, want := range []string{
		"`display_label` stays NULL on every account row",
		"the account id is read, never kept: only its HMAC is\nstored, as `external_ref`",
		"never stored (section 2d, rule (d))",
		"match_unavailable",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("ADR 0017 lacks %q", want)
		}
	}
	// The markdown link check: every relative link target exists.
	link := regexp.MustCompile(`\]\(([^)#\s]+)(#[^)]*)?\)`)
	for _, m := range link.FindAllStringSubmatch(text, -1) {
		target := m[1]
		if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
			continue
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(path), target)); err != nil {
			t.Errorf("ADR 0017 links to %s, which does not exist", target)
		}
	}
}
