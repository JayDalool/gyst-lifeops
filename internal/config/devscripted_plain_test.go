//go:build !devscripted

package config

import (
	"strings"
	"testing"
)

// GYST-339 c2: a production (plain) build refuses the dev switch at any value,
// and the error names the variable only.
func TestPlainBuildRefusesTheDevScriptedSwitch(t *testing.T) {
	for _, v := range []string{"1", "0", "true", " ", "yes"} {
		_, err := load(t, nil, env(DevScriptedEnv, v))
		if err == nil || !strings.Contains(err.Error(), DevScriptedEnv) {
			t.Errorf("value %q: err = %v, want one naming %s", v, err, DevScriptedEnv)
			continue
		}
		if strings.Contains(err.Error(), "\""+v+"\"") && strings.TrimSpace(v) != "" {
			t.Errorf("value %q was echoed in %q", v, err)
		}
	}
	c, err := load(t, nil, env())
	if err != nil || c.DevScripted != "" || c.DevScriptedOn() {
		t.Fatalf("unset must load as today: %+v %v", c, err)
	}
}

// Even a Config built by hand with the switch set is never "on" in a plain build.
func TestPlainBuildNeverReportsTheSwitchOn(t *testing.T) {
	if (Config{DevScripted: "1"}).DevScriptedOn() {
		t.Fatal("DevScriptedOn is true in a plain build")
	}
}
