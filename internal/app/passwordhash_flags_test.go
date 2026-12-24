package app

import (
	"strings"
	"testing"

	"lifeops-tracker/internal/config"
)

// The pre-scan takes its flag names and kinds from the flag set Load parses, so
// a flag added to Load is handled here without a second list.
func TestPasswordHashScanFollowsTheRegisteredFlags(t *testing.T) {
	kinds := config.FlagKinds()
	if len(kinds) == 0 || !kinds[config.PasswordHashFlag] {
		t.Fatalf("the shared flag list is wrong: %v", kinds)
	}
	for name, isBool := range kinds {
		if name == config.PasswordHashFlag {
			continue
		}
		next := "-" + name
		if isBool {
			// A boolean takes no separate value: the flag after it still counts.
			if !passwordHashFlagRequested([]string{next, "-" + config.PasswordHashFlag}) {
				t.Errorf("boolean -%s must not swallow the next argument", name)
			}
			continue
		}
		// A value flag consumes -passwordhash as its value; an inline value does not.
		if passwordHashFlagRequested([]string{next, "-" + config.PasswordHashFlag}) {
			t.Errorf("-%s must consume -passwordhash as its value", name)
		}
		if !passwordHashFlagRequested([]string{next + "=x", "--" + config.PasswordHashFlag}) {
			t.Errorf("-%s=x takes its inline value", name)
		}
		if !passwordHashFlagRequested([]string{"--" + name, "v", "-" + config.PasswordHashFlag}) {
			t.Errorf("--%s v then -passwordhash must request it", name)
		}
	}
}

func TestPasswordHashScanSemanticsUnchanged(t *testing.T) {
	cases := map[string]bool{
		"-passwordhash=1":                true,
		"-passwordhash=true":             true,
		"-passwordhash=false":            false,
		"-passwordhash=0":                false,
		"-passwordhash=maybe":            false,
		"-seed=false -passwordhash":      true,
		"-sync-migrations -passwordhash": false,
		"-unknown -passwordhash":         true,
		"-- -passwordhash":               false,
		"- -passwordhash":                false,
		"pos -passwordhash":              false,
	}
	for args, want := range cases {
		if got := passwordHashFlagRequested(strings.Fields(args)); got != want {
			t.Errorf("passwordHashFlagRequested(%q) = %v, want %v", args, got, want)
		}
	}
}
