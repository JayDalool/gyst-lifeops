package handlers

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// GYST-184: the Settings Data card shows the last backup from the shared
// status reader. Fixture values are synthetic.
func backupPage(t *testing.T, body string, path string) string {
	t.Helper()
	h := authHandler(t)
	now := time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC)
	h.Service.Now = func() time.Time { return now }
	// A fixed offset keeps the local-time expectation independent of tz rules.
	h.Service.Loc = time.FixedZone("test", -6*3600)
	if path == "" {
		path = filepath.Join(t.TempDir(), "synthetic_status.json")
		if body != "\x00none" {
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.Service.BackupStatusPath = path
	return getSettings(t, h, signIn(t, h))
}

func backupBody(age time.Duration, result string, verified bool) string {
	now := time.Date(2026, 11, 5, 18, 0, 0, 0, time.UTC)
	v := "false"
	if verified {
		v = "true"
	}
	return `{"finished_at":"` + now.Add(-age).Format(time.RFC3339) + `","result":"` + result + `","verified":` + v + `,"location":"/synthetic/secret-place"}`
}

func TestSettingsBackupLine(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    []string
		notWant []string
	}{
		{"fresh ok", backupBody(2*time.Hour, "ok", true), []string{"Nov 5, 2026, 10:00 AM", "<strong>OK</strong>"}, []string{"Late:", "Unknown", "Failed"}},
		{"just under 36h", backupBody(36*time.Hour-time.Minute, "ok", true), []string{"<strong>OK</strong>"}, []string{"Late:"}},
		{"exactly 36h", backupBody(36*time.Hour, "ok", true), []string{"<strong>OK</strong>", "Late:", "at least 36 hours ago"}, []string{"more than 36"}},
		{"just under 72h", backupBody(72*time.Hour-time.Minute, "ok", true), []string{"Late:"}, nil},
		{"exactly 72h", backupBody(72*time.Hour, "ok", true), []string{"Late:"}, nil},
		{"failed", backupBody(time.Hour, "failed", true), []string{"<strong>Failed</strong>"}, []string{"Late:"}},
		{"unverified", backupBody(time.Hour, "ok", false), []string{"<strong>Failed</strong>"}, []string{"<strong>OK</strong>"}},
		{"failed and old", backupBody(40*time.Hour, "failed", false), []string{"<strong>Failed</strong>", "Late:"}, nil},
		{"invalid json", "{nope", []string{"<strong>Unknown</strong>"}, []string{"<strong>OK</strong>"}},
		{"oversized", paddedBackup(64<<10 + 1), []string{"<strong>Unknown</strong>"}, []string{"<strong>OK</strong>"}},
		{"at the cap", paddedBackup(64 << 10), []string{"<strong>OK</strong>"}, []string{"<strong>Unknown</strong>"}},
		{"only finished_at", `{"finished_at":"2026-11-05T16:00:00Z"}`, []string{"<strong>Unknown</strong>"}, []string{"<strong>Failed</strong>", "<strong>OK</strong>"}},
		{"conflicting result", `{"finished_at":"2026-11-05T16:00:00Z","result":"failed","result":"ok","verified":true}`, []string{"<strong>Unknown</strong>"}, []string{"<strong>Failed</strong>", "<strong>OK</strong>"}},
		{"verified null", `{"finished_at":"2026-11-05T16:00:00Z","result":"ok","verified":null}`, []string{"<strong>Unknown</strong>"}, []string{"<strong>Failed</strong>", "<strong>OK</strong>"}},
		{"blank result", `{"finished_at":"2026-11-05T16:00:00Z","result":"","verified":true}`, []string{"<strong>Unknown</strong>"}, []string{"<strong>Failed</strong>", "<strong>OK</strong>"}},
		{"whitespace result", `{"finished_at":"2026-11-05T16:00:00Z","result":"   ","verified":true}`, []string{"<strong>Unknown</strong>"}, []string{"<strong>Failed</strong>", "<strong>OK</strong>"}},
		{"explicit false verified", `{"finished_at":"2026-11-05T16:00:00Z","result":"ok","verified":false}`, []string{"<strong>Failed</strong>"}, []string{"<strong>Unknown</strong>"}},
		{"metadata ignored", `{"finished_at":"2026-11-05T16:00:00Z","result":"ok","verified":true,"extra":{"a":1}}`, []string{"<strong>OK</strong>"}, nil},
		{"future", backupBody(-time.Hour, "ok", true), []string{"<strong>Unknown</strong>"}, []string{"<strong>OK</strong>"}},
		{"missing file", "\x00none", []string{"<strong>Unknown</strong>", "GYST can't see a backup"}, []string{"<strong>OK</strong>"}},
	}
	for _, c := range cases {
		page := backupPage(t, c.body, "")
		for _, w := range c.want {
			if !strings.Contains(page, w) {
				t.Errorf("%s: page is missing %q", c.name, w)
			}
		}
		for _, w := range c.notWant {
			if strings.Contains(page, w) {
				t.Errorf("%s: page has %q", c.name, w)
			}
		}
		for _, leak := range []string{"synthetic_status", "secret-place", "last_run", ".json", "no such file"} {
			if strings.Contains(page, leak) {
				t.Errorf("%s: page leaks %q", c.name, leak)
			}
		}
	}
}

func TestSettingsBackupUnconfiguredIsUnknown(t *testing.T) {
	h := authHandler(t)
	h.Service.BackupStatusPath = ""
	page := getSettings(t, h, signIn(t, h))
	if !strings.Contains(page, "<strong>Unknown</strong>") || strings.Contains(page, "<strong>OK</strong>") {
		t.Fatal("unconfigured path must show Unknown")
	}
}

func paddedBackup(total int) string {
	base := `{"finished_at":"2026-11-05T16:00:00Z","result":"ok","verified":true,"note":"`
	return base + strings.Repeat("x", total-len(base)-2) + `"}`
}

func TestSettingsBackupNonRegularIsUnknown(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "synthetic_real.json")
	if err := os.WriteFile(real, []byte(backupBody(time.Hour, "ok", true)), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	fifo := filepath.Join(dir, "pipe.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"symlink": link, "fifo": fifo, "directory": dir} {
		page := backupPage(t, "", path)
		if !strings.Contains(page, "<strong>Unknown</strong>") || strings.Contains(page, "<strong>OK</strong>") {
			t.Errorf("%s: not Unknown", name)
		}
	}
}
