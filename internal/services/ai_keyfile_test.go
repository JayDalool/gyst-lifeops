package services

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// GYST-201 K1: the AI key file now follows sealbox's file rules, which are
// stricter than before in two ways: a link is refused (before, a link to a
// good key file was followed) and a file owned by another user is refused
// (before, only the mode was checked). Both are intended: the credential store
// uses the same rules. The owner rule can't be driven without root, so only
// the link rule has a test.
func TestAIKeyFileThroughASymlinkIsRefused(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.key")
	if err := os.WriteFile(real, make([]byte, aiDataKeyBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "ai_settings.key")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	s := &Service{AIKeyPath: link}
	if _, err := s.loadDataKey(); !errors.Is(err, ErrAIKeyFile) {
		t.Fatalf("symlink to a good key file: got %v, want ErrAIKeyFile", err)
	}
	if _, err := s.ensureDataKey(); !errors.Is(err, ErrAIKeyFile) {
		t.Fatalf("ensure over a symlink: got %v, want ErrAIKeyFile", err)
	}
	if got, _ := os.ReadFile(real); len(got) != aiDataKeyBytes || got[0] != 0 {
		t.Fatal("the target file was changed")
	}
}
