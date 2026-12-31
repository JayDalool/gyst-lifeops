package assistant_test

import (
	"regexp"
	"strings"
	"testing"

	"lifeops-tracker/internal/assistant"
)

// GYST-267: the Secretary must say a source is "not available yet" and never
// send Jay to a setting for a mail or calendar source that GYST does not read.

func TestRulesSayAnUnbuiltSourceIsNotAvailable(t *testing.T) {
	if !strings.Contains(assistant.Rules, "is not available in GYST yet") {
		t.Fatal("the rules do not say an unbuilt source is not available in GYST yet")
	}
}

func TestRulesNeverPointAtSettings(t *testing.T) {
	low := strings.ToLower(assistant.Rules)
	for _, bad := range []string{"gyst settings", "integrations", "/settings"} {
		if strings.Contains(low, bad) {
			t.Errorf("rules contain %q", bad)
		}
	}
	pair := regexp.MustCompile(`connect|add |turn on`)
	for _, s := range regexp.MustCompile(`[.\n]`).Split(low, -1) {
		if strings.Contains(s, "settings") && pair.MatchString(s) && !strings.Contains(s, "never") {
			t.Errorf("sentence pairs connect/add/turn on with Settings without never: %q", s)
		}
	}
}

func TestRulesKeepTheUnrelatedPointers(t *testing.T) {
	for _, keep := range []string{"Never write URLs", "say where in GYST he can do it"} {
		if !strings.Contains(assistant.Rules, keep) {
			t.Errorf("rules lost %q", keep)
		}
	}
}

func TestSourceRuleReachesTheProvider(t *testing.T) {
	r := newRig(t, text("ok"))
	r.on()
	if _, err := r.ask("what is in my Gmail?"); err != nil {
		t.Fatal(err)
	}
	if raw := r.net.rawAll(); !strings.Contains(raw, "is not available in GYST yet") {
		t.Fatal("the source rule is not in the request sent to the provider")
	}
}
