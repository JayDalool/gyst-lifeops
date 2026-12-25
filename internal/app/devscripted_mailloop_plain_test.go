//go:build !devscripted

package app

import (
	"path/filepath"
	"testing"
)

// GYST-323: a normal build must still start the real mail sync loop. The
// scripted build skips it (see the tagged twin); this fails if that skip ever
// leaks into the plain build.
func TestPlainBuildStartsTheRealMailSyncLoop(t *testing.T) {
	var started []string
	onSpawn = func(name string) { started = append(started, name) }
	defer func() { onSpawn = nil }()
	a := syncApp(t, filepath.Join(t.TempDir(), "lifeops.db"), nil)
	defer a.Close()
	for _, n := range started {
		if n == "zoho_mail" {
			return
		}
	}
	t.Fatalf("the zoho_mail loop was not started; started: %v", started)
}
