//go:build !devscripted

package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lifeops-tracker/internal/config"
)

// GYST-339 c2: a production (plain) build fails closed when the dev switch is
// set, before anything is created.
func TestPlainBuildNewRefusesTheSwitchBeforeTouchingDisk(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "gyst.db")
	cfg := Config{DBPath: dbPath, MigrationsDir: "../../migrations", TemplateDir: "../../web/templates", StaticDir: "../../web/static", DevScripted: "1"}
	a, err := New(cfg)
	if err == nil || a != nil || !strings.Contains(err.Error(), config.DevScriptedEnv) {
		t.Fatalf("New = %v, %v; want an error naming the variable", a, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("New created files before refusing: %v", entries)
	}
	// Any other non-empty value is refused the same way, and the value is not echoed.
	cfg.DevScripted = "sentinel-value"
	if _, err := New(cfg); err == nil || strings.Contains(err.Error(), "sentinel-value") {
		t.Fatalf("New with another value: %v", err)
	}
}

// `lifeops config` shows the same named error and creates nothing.
func TestPlainBuildRunConfigRefusesTheSwitch(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	err := RunConfig([]string{"-db", filepath.Join(dir, "never.db")}, testEnv(config.DevScriptedEnv, "1"), noFile, &out)
	if err == nil || !strings.Contains(err.Error(), config.DevScriptedEnv) {
		t.Fatalf("err = %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("lifeops config created files: %v", entries)
	}
}
