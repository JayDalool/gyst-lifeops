//go:build devscripted

package app

import (
	"path/filepath"
	"testing"
)

// GYST-323: with the switch on, the scripted fixture stands in for the mail
// account, so the real mail sync loop must not start (its tick would sweep the
// fixture rows away). The calendar loop is unaffected. Twin of the plain test.
func TestScriptedBuildSkipsTheRealMailSyncLoop(t *testing.T) {
	var started []string
	onSpawn = func(name string) { started = append(started, name) }
	defer func() { onSpawn = nil }()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), func(c *Config) { c.DevScripted = "1" })
	defer a.Close()
	calendar := false
	for _, n := range started {
		if n == "zoho_mail" {
			t.Fatalf("the real zoho_mail loop was started in the scripted build: %v", started)
		}
		calendar = calendar || n == "calendar"
	}
	if !calendar {
		t.Fatalf("calendar loop missing, so the spawn seam did not see New: %v", started)
	}
}
