//go:build devscripted

package app

import (
	"context"
	"database/sql"
	"errors"
	"log"

	"lifeops-tracker/internal/config"
	"lifeops-tracker/internal/devscripted"
	"lifeops-tracker/internal/handlers"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/spendmeter"
)

// refuseDevScripted: a scripted build accepts only the exact value 1 (config
// checks the same, this covers a Config built by hand).
func refuseDevScripted(cfg Config) error {
	if cfg.DevScripted != "" && cfg.DevScripted != "1" {
		return errors.New(config.DevScriptedEnv + " must be exactly 1 or unset")
	}
	return nil
}

// wireDevScripted (GYST-339) gives the Secretary its own meter whose only send
// is the in-process scripted transport, and makes the shared meter, which the
// Coach and the meal-photo path use, refuse every send. So with the switch on
// nothing leaves the process, whatever feature asks. Both meters write to the
// same ledger and run the same gate, so spend rules and audit stay the real ones.
func wireDevScripted(cfg Config, h *handlers.Handler, shared *spendmeter.Meter, ledger *spendmeter.Ledger, gate spendmeter.Gate, syncDB *sql.DB) error {
	if err := refuseDevScripted(cfg); err != nil {
		return err
	}
	if !cfg.DevScriptedOn() {
		return nil
	}
	shared.Next = devscripted.RefuseAll()
	secretary := &spendmeter.Meter{Ledger: ledger, Gate: gate, Next: devscripted.New()}
	h.UseDevScriptedSecretary(secretary)
	// GYST-323: a synthetic mail source so the mail switch can be checked with no
	// sign-in. It replaces the real one, so no real mailbox is read in this build.
	// Its rows go through the real store into this run's own sync.db. Without a
	// sync.db the mail stays off, as in a normal build.
	if syncDB != nil {
		h.Mail = nil
		if err := h.UseDevScriptedMail(context.Background(), repository.NewMailStore(syncDB)); err != nil {
			return err
		}
	}
	// A fixed banner so a scripted build is never mistaken for a real one.
	log.Printf("DEV SCRIPTED SECRETARY: on. Replies are scripted, no AI provider is called, all other AI sends are refused.")
	return nil
}
