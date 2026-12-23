package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"lifeops-tracker/internal/db"
	"lifeops-tracker/internal/services"
)

// GYST-325: the app builds the OAuth connector before the handlers, so the send
// transport is set when the approvals engine registers its kinds.

func wiringConfig(t *testing.T) Config {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(appTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return Config{DBPath: filepath.Join(t.TempDir(), "gyst.db"), MigrationsDir: "../../migrations", TemplateDir: "../../web/templates",
		StaticDir: "../../web/static", PasswordHash: string(hash)}
}

func TestAppWiresTheZohoSenderClosedUntilSettingsAllowsIt(t *testing.T) {
	a, err := New(wiringConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.service.MailSender == nil || a.service.MailGate == nil {
		t.Fatal("the sender or its gate is not wired")
	}
	if a.service.MailGate(context.Background()) {
		t.Fatal("the gate is open with no company account")
	}
	found := false
	for _, act := range a.service.SecretaryActions() {
		if act.Kind() == services.KindMailSend {
			found = true
		}
	}
	if !found {
		t.Fatal("the mail kind is not registered")
	}
}

// A registry error still closes the database and returns the registry error.
func TestAppOAuthRegistryErrorStillClosesTheDatabase(t *testing.T) {
	cfg := wiringConfig(t)
	cfg.ZohoRegion = "nowhere"
	a, err := New(cfg)
	if err == nil || !strings.Contains(err.Error(), "oauth registry") {
		if a != nil {
			a.Close()
		}
		t.Fatalf("err %v", err)
	}
	// Closed: the file opens again and takes a write.
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec(`CREATE TABLE wiring_probe (id INTEGER)`); err != nil {
		t.Fatalf("the database was left open: %v", err)
	}
}
