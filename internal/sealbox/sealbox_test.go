package sealbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// GYST-201 K1. Every value here is made up.

func base() Binding {
	return Binding{Label: "gyst:credential:v1", UID: strings.Repeat("a", 32), Integration: "google_calendar", Kind: "oauth_refresh",
		Account: strings.Repeat("c", 32), ScopeProfile: "google_calendar.read", KeyID: strings.Repeat("1", 32), Generation: 1}
}

func freshKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, KeyBytes)
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

func TestSealOpenRoundTripAndEveryBoundFieldMatters(t *testing.T) {
	key := freshKey(t)
	b := base()
	ct, n, err := Seal(key, b.AAD(), []byte("fictional-refresh-0000"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("fictional")) {
		t.Fatal("ciphertext holds the plaintext")
	}
	if got, err := Open(key, b.AAD(), ct, n); err != nil || string(got) != "fictional-refresh-0000" {
		t.Fatalf("round trip: %v", err)
	}
	muts := map[string]func(*Binding){
		"label":       func(x *Binding) { x.Label = "gyst:credential:v2" },
		"uid":         func(x *Binding) { x.UID = strings.Repeat("b", 32) },
		"integration": func(x *Binding) { x.Integration = "google_mail" },
		"kind":        func(x *Binding) { x.Kind = "ai_key" },
		"account":     func(x *Binding) { x.Account = strings.Repeat("d", 32) },
		"scope":       func(x *Binding) { x.ScopeProfile = "google_calendar.write" },
		"key id":      func(x *Binding) { x.KeyID = strings.Repeat("2", 32) },
		"generation":  func(x *Binding) { x.Generation = 2 },
		// A boundary moved between two fields: same concatenation, different split.
		"boundary": func(x *Binding) { x.Integration, x.Kind = "google_calendaro", "auth_refresh" },
	}
	for name, f := range muts {
		x := b
		f(&x)
		if _, err := Open(key, x.AAD(), ct, n); !errors.Is(err, ErrOpen) {
			t.Errorf("opened with another %s", name)
		}
	}
	for i := range ct {
		c2 := append([]byte(nil), ct...)
		c2[i] ^= 1
		if _, err := Open(key, b.AAD(), c2, n); err == nil {
			t.Fatalf("flipped byte %d opened", i)
		}
	}
	other := freshKey(t)
	other[0] ^= 0xff
	if _, err := Open(other, b.AAD(), ct, n); err == nil {
		t.Error("opened with another key")
	}
	if _, err := Open(key, b.AAD(), ct, n[:5]); err == nil {
		t.Error("opened with a short nonce")
	}
	if _, err := Open(key[:31], b.AAD(), ct, n); err == nil {
		t.Error("opened with a short key")
	}
}

// The prefix lengths are what stop a moved boundary: without them the two
// bindings below would produce the same bytes (the mutant this guards).
func TestAADIsLengthPrefixed(t *testing.T) {
	x, y := base(), base()
	y.Integration, y.Kind = "google_calendaro", "auth_refresh"
	if bytes.Equal(x.AAD(), y.AAD()) {
		t.Fatal("moved boundary gives the same associated data")
	}
	plain := func(b Binding) string { return b.Label + b.UID + b.Integration + b.Kind }
	if plain(x) != plain(y) {
		t.Fatal("test premise: the unprefixed concatenation must collide")
	}
}

func TestNonceNeverRepeats(t *testing.T) {
	key := freshKey(t)
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		_, n, err := Seal(key, nil, []byte("x"))
		if err != nil {
			t.Fatal(err)
		}
		if seen[string(n)] {
			t.Fatalf("nonce repeated at %d", i)
		}
		seen[string(n)] = true
	}
}

func TestSecretNeverPrints(t *testing.T) {
	s := NewSecret([]byte("fictional-secret-value-123"))
	type holder struct{ S Secret }
	js, err := json.Marshal(holder{s})
	if err != nil {
		t.Fatal(err)
	}
	var logbuf bytes.Buffer
	slog.New(slog.NewTextHandler(&logbuf, nil)).Info("x", "s", s, "h", holder{s})
	outs := []string{
		fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s %q %x %d", s, s, s, s, s, s, s), fmt.Sprint(holder{s}), fmt.Sprintf("%+v", &holder{s}),
		string(js), logbuf.String(), fmt.Errorf("wrapped: %w", s).Error(),
	}
	for _, o := range outs {
		if strings.Contains(o, "fictional") || strings.Contains(o, "66696374") {
			t.Fatalf("secret printed: %q", o)
		}
	}
	if !strings.Contains(fmt.Sprint(s), "[redacted]") {
		t.Fatal("no redaction marker")
	}
}

func TestKeyFileRules(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "k.key")
	if _, err := ReadKeyFile(path); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("missing: %v", err)
	}
	k, err := CreateKeyFile(path)
	if err != nil || len(k) != KeyBytes {
		t.Fatal(err)
	}
	got, err := ReadKeyFile(path)
	if err != nil || !bytes.Equal(got, k) {
		t.Fatalf("read back: %v", err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	// Never overwritten.
	if _, err := CreateKeyFile(path); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("second create: %v", err)
	}
	if again, _ := ReadKeyFile(path); !bytes.Equal(again, k) {
		t.Fatal("key changed by a second create")
	}

	bad := map[string]func(p string){
		"31 bytes": func(p string) { os.WriteFile(p, make([]byte, 31), 0o600) },
		"33 bytes": func(p string) { os.WriteFile(p, make([]byte, 33), 0o600) },
		"mode 0640": func(p string) {
			os.WriteFile(p, make([]byte, 32), 0o600)
			os.Chmod(p, 0o640)
		},
		"symlink":          func(p string) { os.WriteFile(p+".real", make([]byte, 32), 0o600); os.Symlink(p+".real", p) },
		"dangling symlink": func(p string) { os.Symlink(p+".nowhere", p) },
		"folder":           func(p string) { os.Mkdir(p, 0o700) },
		"empty":            func(p string) { os.WriteFile(p, nil, 0o600) },
	}
	for name, mk := range bad {
		p := filepath.Join(t.TempDir(), "x.key")
		mk(p)
		if _, err := ReadKeyFile(p); !errors.Is(err, ErrKeyFile) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := CreateKeyFile(p); err == nil {
			t.Errorf("%s: create over it succeeded", name)
		}
	}
	// A fixed text, no path.
	if _, err := ReadKeyFile(filepath.Join(dir, "nope", "x.key")); err != nil && strings.Contains(err.Error(), dir) {
		t.Fatalf("error names a path: %v", err)
	}
}

func TestKeyDirRules(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "credentials")
	if err := CheckKeyDir(dir, false); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("absent: %v", err)
	}
	if err := CheckKeyDir(dir, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("made with %v", fi.Mode().Perm())
	}
	os.Chmod(dir, 0o755)
	if err := CheckKeyDir(dir, false); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("0755: %v", err)
	}
	os.Chmod(dir, 0o700)
	link := filepath.Join(root, "link")
	os.Symlink(dir, link)
	if err := CheckKeyDir(link, false); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("symlink folder: %v", err)
	}
	file := filepath.Join(root, "file")
	os.WriteFile(file, nil, 0o600)
	if err := CheckKeyDir(file, false); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("a file: %v", err)
	}
}
