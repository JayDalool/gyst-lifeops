package guard

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// GYST-270: data/sync.db is not in the backup, so the restore runbook, the image
// and the permission scan must all know the file (ADR 0002).

func readRepoFile(t *testing.T, rel ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", ".."}, rel...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var syncFiles = []string{"sync.db", "sync.db-wal", "sync.db-shm"}

// Part B moves sync.db, -wal and -shm aside with lifeops.db* (B4), checks them
// gone before B5, moves them in both rollback loops, and says restore means
// re-sync.
func TestRestoreRunbookMovesSyncDBToo(t *testing.T) {
	doc := readRepoFile(t, "docs", "runbooks", "restore.md")
	moves := regexp.MustCompile(`for f in (lifeops\.db[^;]*); do`).FindAllStringSubmatch(doc, -1)
	if len(moves) != 3 { // B4, and the two rollback loops of Part C
		t.Fatalf("%d move loops in the runbook, want 3 (B4 and both rollback loops)", len(moves))
	}
	for i, m := range moves {
		for _, f := range append([]string{"lifeops.db", "lifeops.db-wal", "lifeops.db-shm"}, syncFiles...) {
			if !strings.Contains(" "+m[1]+" ", " "+f+" ") {
				t.Errorf("loop %d does not move %s: %s", i+1, f, m[1])
			}
		}
	}
	// The B5 check refuses to install while any of the six is still in data/.
	i := strings.Index(doc, "### B5.")
	j := strings.Index(doc, "### B6.")
	if i < 0 || j < i {
		t.Fatal("B5 or B6 not found")
	}
	for _, f := range syncFiles {
		if !strings.Contains(doc[i:j], "data/"+f+" ") && !strings.Contains(doc[i:j], "data/"+f+";") {
			t.Errorf("B5 does not check data/%s", f)
		}
	}
	// The B4 note names sync.db* and says restore means re-sync.
	k := strings.Index(doc, "### B4.")
	if k < 0 || k > i {
		t.Fatal("B4 not found")
	}
	b4 := strings.Join(strings.Fields(doc[k:i]), " ") // the note wraps lines
	if !strings.Contains(b4, "no `sync.db*`") || !strings.Contains(b4, "Restore means re-sync") {
		t.Error("B4 does not say sync.db* must leave data/ and that restore means re-sync")
	}
}

// The final image stage copies migrations_sync right after migrations, or sync.db
// could not be migrated in a container.
func TestDockerfileCopiesTheSyncMigrations(t *testing.T) {
	lines := strings.Split(readRepoFile(t, "Dockerfile"), "\n")
	for i, l := range lines {
		if l == "COPY migrations /app/migrations" {
			if i+1 >= len(lines) || lines[i+1] != "COPY migrations_sync /app/migrations_sync" {
				t.Fatalf("the line after COPY migrations is %q", lines[i+1])
			}
			return
		}
	}
	t.Fatal("COPY migrations /app/migrations not found")
}

// The GYST-VN-009 scan lists sync.db, sync.db-wal, sync.db-shm and a set-aside
// sync.broken-*.db when they carry group or other bits, and says OK at 0600.
func TestPermissionScanListsSyncDBFiles(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	root := t.TempDir()
	data := filepath.Join(root, "app", "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	names := append(append([]string{}, syncFiles...), "sync.broken-20261222T100000Z.db", "sync.broken-20261222T100000Z.db-wal", "sync.broken-20261222T100000Z.db-shm")
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(data, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chmod(filepath.Join(data, n), 0o644)
	}
	script := filepath.Join("..", "..", "scripts", "ops", "vn009-permission-check.sh")
	out, err := exec.Command("bash", script, root).CombinedOutput()
	if err == nil {
		t.Fatalf("scan said OK with wide sync files: %s", out)
	}
	for _, n := range names {
		if !strings.Contains(string(out), filepath.Join(data, n)+"\n") {
			t.Errorf("the scan did not list %s:\n%s", n, out)
		}
	}
	for _, n := range names {
		os.Chmod(filepath.Join(data, n), 0o600)
	}
	if out, err := exec.Command("bash", script, root).CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "OK") {
		t.Errorf("scan at 0600: %v %s", err, out)
	}
}
