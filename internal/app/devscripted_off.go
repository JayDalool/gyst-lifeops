//go:build !devscripted

package app

import (
	"database/sql"
	"errors"

	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/handlers"
	"lifeops-tracker/internal/spendmeter"
)

// errDevScriptedPlain names the variable only, never its value.
var errDevScriptedPlain = errors.New(config.DevScriptedEnv + " is not supported in this build; unset it")

// refuseDevScripted is the first thing New does (GYST-339, plan review
// condition 1): a production build with the switch set must stop before the
// database file is created or any loop starts. config.Load refuses it too; this
// is the second layer for a Config built some other way.
func refuseDevScripted(cfg Config) error {
	if cfg.DevScripted != "" {
		return errDevScriptedPlain
	}
	return nil
}

// wireDevScripted is a no-op in a plain build, with the same refusal as a last
// layer should the first one ever be bypassed.
func wireDevScripted(cfg Config, _ *handlers.Handler, _ *spendmeter.Meter, _ *spendmeter.Ledger, _ spendmeter.Gate, _ *sql.DB) error {
	return refuseDevScripted(cfg)
}
