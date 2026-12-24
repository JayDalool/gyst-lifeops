//go:build devscripted

package config

import (
	"strings"
	"testing"
)

// GYST-339 c2: in a scripted build only the exact value 1 turns it on; anything
// else, or any real provider setting beside it, stops the start.
func TestScriptedBuildAcceptsOnlyExactlyOne(t *testing.T) {
	c, err := load(t, nil, env(DevScriptedEnv, "1"))
	if err != nil || !c.DevScriptedOn() {
		t.Fatalf("flag 1: %+v %v", c, err)
	}
	c, err = load(t, nil, env())
	if err != nil || c.DevScriptedOn() {
		t.Fatalf("unset: %+v %v", c, err)
	}
	for _, v := range []string{"0", "true", " ", "11", "yes"} {
		if _, err := load(t, nil, env(DevScriptedEnv, v)); err == nil || !strings.Contains(err.Error(), DevScriptedEnv) {
			t.Errorf("value %q: err = %v", v, err)
		}
	}
}

// Condition 3 of the plan review: the NAME_FILE forms of the provider
// credentials and the browser-check URL count as real provider settings too.
func TestScriptedBuildRefusesRealProviderSettings(t *testing.T) {
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY_FILE", "OPENAI_API_KEY", "OPENAI_API_KEY_FILE",
		"HEALTH_AI_PROVIDER", "GYST_BROWSERCHECK_ANTHROPIC_URL",
	} {
		_, err := load(t, nil, env(DevScriptedEnv, "1", name, "/fictional/value"))
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), DevScriptedEnv) {
			t.Errorf("%s beside the switch: err = %v", name, err)
		}
		if strings.Contains(err.Error(), "/fictional/value") {
			t.Errorf("%s: the value was echoed: %v", name, err)
		}
	}
}

func TestScriptedSummaryShowsOnAndOff(t *testing.T) {
	on, _ := load(t, nil, env(DevScriptedEnv, "1"))
	off, _ := load(t, nil, env())
	has := func(c Config, line string) bool {
		for _, l := range c.Summary() {
			if l == line {
				return true
			}
		}
		return false
	}
	if !has(on, DevScriptedEnv+": on") || !has(off, DevScriptedEnv+": off") {
		t.Fatal("Summary does not show the switch")
	}
}
