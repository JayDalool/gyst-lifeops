//go:build !windows

package sealbox

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

type fakeInfo struct{ uid uint32 }

func (fakeInfo) Name() string       { return "k" }
func (fakeInfo) Size() int64        { return KeyBytes }
func (fakeInfo) Mode() os.FileMode  { return 0o600 }
func (fakeInfo) ModTime() time.Time { return time.Time{} }
func (fakeInfo) IsDir() bool        { return false }
func (f fakeInfo) Sys() any         { return &syscall.Stat_t{Uid: f.uid} }

// GYST-201 K1: the owner rule, without root. A file whose owner is not the
// process user is refused, for a key file and for the key folder; with the
// rule forced to true (mutation) these tests fail.
func TestOwnerRule(t *testing.T) {
	if !ownedBy(fakeInfo{uid: 4242}, 4242) || ownedBy(fakeInfo{uid: 4242}, 4243) {
		t.Fatal("ownedBy compares the wrong ids")
	}
	if ownedBy(plainInfo{}, 0) {
		t.Fatal("a FileInfo with no owner counts as ours")
	}

	dir := t.TempDir()
	keyDir := filepath.Join(dir, "credentials")
	if err := CheckKeyDir(keyDir, true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(keyDir, "k.key")
	if _, err := CreateKeyFile(path); err != nil {
		t.Fatal(err)
	}
	real := os.Geteuid()
	defer func() { geteuid = os.Geteuid }()

	geteuid = func() int { return real }
	if _, err := ReadKeyFile(path); err != nil {
		t.Fatalf("own file: %v", err)
	}
	if err := CheckKeyDir(keyDir, false); err != nil {
		t.Fatalf("own folder: %v", err)
	}
	// The process now "is" another user: the same files are not its own.
	geteuid = func() int { return real + 1 }
	if _, err := ReadKeyFile(path); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("key file owned by another user: %v", err)
	}
	if err := CheckKeyDir(keyDir, false); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("folder owned by another user: %v", err)
	}
}

type plainInfo struct{ fakeInfo }

func (plainInfo) Sys() any { return nil }
