package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-111: a data directory the process cannot write must make Open fail with
// the OS error text ("permission denied"), not SQLite's bare
// "unable to open database file (14)", so the non-root container's startup log
// says what is wrong.
func TestOpenReportsPermissionDeniedForAnUnwritableDirectory(t *testing.T) {
	// Root ignores directory permission bits, so the open would succeed and the
	// test would prove nothing; it runs only as an ordinary user.
	if os.Geteuid() == 0 {
		t.Skip("running as root: directory permissions are not enforced")
	}

	locked := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	database, err := Open(filepath.Join(locked, "lifeops.db"))
	if err == nil {
		database.Close()
		t.Fatal("Open succeeded in a read-only directory")
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("Open error %q does not say permission denied", err)
	}
}
