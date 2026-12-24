package config

// GYST-339: the dev-only scripted Secretary switch. The variable is read in
// every build so a production build can refuse it; only a -tags devscripted
// build (devscripted_on.go) can ever act on it.
const (
	// DevScriptedEnv names the switch; errors name it and never a value.
	DevScriptedEnv  = "GYST_DEV_SCRIPTED_SECRETARY"
	browsercheckEnv = "GYST_BROWSERCHECK_ANTHROPIC_URL"
)

// DevScriptedOn reports whether the scripted Secretary is on: a devscripted
// build and the value exactly "1". Always false in a plain build.
func (c Config) DevScriptedOn() bool {
	return devScriptedBuild && c.DevScripted == "1"
}

func (l *loader) validateDevScripted(c Config) {
	if c.DevScripted == "" {
		return
	}
	if !devScriptedBuild {
		// A production build must not start with the switch set at all, so a
		// copied dev environment can never run quietly without its effect.
		l.fail("%s is not supported in this build; unset it", DevScriptedEnv)
		return
	}
	if c.DevScripted != "1" {
		l.fail("%s must be exactly 1 or unset", DevScriptedEnv)
		return
	}
	// A scripted build never carries real provider settings, so nothing here
	// can reach a real provider or hold real credentials. The NAME_FILE forms
	// count too: they would load a credential from disk.
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY_FILE",
		"OPENAI_API_KEY", "OPENAI_API_KEY_FILE",
		"HEALTH_AI_PROVIDER", browsercheckEnv,
	} {
		if l.getenv(name) != "" {
			l.fail("%s must not be set together with %s", name, DevScriptedEnv)
		}
	}
}
