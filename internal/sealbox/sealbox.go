// Package sealbox holds the AES-256-GCM sealing and the key-file rules the AI
// key (GYST-169) and the integration credential store (GYST-201) share. It
// uses the standard library only, so a later store (GYST-204) can reuse it
// with its own key and its own label.
package sealbox

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
)

const (
	KeyBytes   = 32
	NonceBytes = 12
)

var (
	// ErrLocked: the other side of LockFile holds the lock.
	ErrLocked = errors.New("sealbox: the lock is held")
	// ErrKeyMissing: no key file at the path. Callers decide whether that
	// means "make one" (only when no ciphertext exists) or "Connect again".
	ErrKeyMissing = errors.New("sealbox: key file missing")
	// ErrKeyFile: the file or its folder is short, long, loose, linked, not
	// ours, or unreadable. The text names no path.
	ErrKeyFile = errors.New("sealbox: key file can't be used")
	// ErrOpen: the ciphertext, nonce, key or bound fields don't match.
	ErrOpen = errors.New("sealbox: can't open")
)

// Secret holds a value that must never reach a log, a page or a message. It
// prints "[redacted]" through fmt, JSON, text marshalling and slog. Only the
// files named in internal/guard/secret_guard_test.go may call Reveal.
type Secret struct{ v []byte }

func NewSecret(b []byte) Secret { return Secret{v: append([]byte(nil), b...)} }

// Reveal returns the bytes. The caller must not keep or print them.
func (s Secret) Reveal() []byte { return s.v }

// Len is the length only.
func (s Secret) Len() int { return len(s.v) }

// Wipe overwrites the bytes. A best effort: Go may have copied them.
func (s Secret) Wipe() {
	for i := range s.v {
		s.v[i] = 0
	}
}

const redacted = "[redacted]"

func (Secret) String() string               { return redacted }
func (Secret) GoString() string             { return redacted }
func (Secret) Error() string                { return redacted }
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }
func (Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (s Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// Binding is every field a sealed value is bound to. A change to any one of
// them makes Open fail.
type Binding struct {
	Label        string // "gyst:credential:v1"
	UID          string
	Integration  string
	Kind         string
	Account      string
	ScopeProfile string
	KeyID        string
	Generation   uint64
}

// AAD is the associated data: each text field length-prefixed (so a shifted
// boundary is a different byte string), then the generation.
func (b Binding) AAD() []byte {
	var buf bytes.Buffer
	for _, s := range []string{b.Label, b.UID, b.Integration, b.Kind, b.Account, b.ScopeProfile, b.KeyID} {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(s)))
		buf.WriteString(s)
	}
	_ = binary.Write(&buf, binary.BigEndian, b.Generation)
	return buf.Bytes()
}

func aead(key []byte) (cipher.AEAD, error) {
	if len(key) != KeyBytes {
		return nil, ErrKeyFile
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plain under key with a fresh random 12-byte nonce.
func Seal(key, aad, plain []byte) (ciphertext, nonce []byte, err error) {
	a, err := aead(key)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	return a.Seal(nil, nonce, plain, aad), nonce, nil
}

// Open decrypts. Any mismatch is ErrOpen with no detail.
func Open(key, aad, ciphertext, nonce []byte) ([]byte, error) {
	a, err := aead(key)
	if err != nil {
		return nil, err
	}
	if len(nonce) != a.NonceSize() {
		return nil, ErrOpen
	}
	plain, err := a.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

// ReadKeyFile reads a key file. It must be a regular file (not a link, not a
// folder), exactly KeyBytes long, owned by this user and closed to group and
// other (checked off Windows, which has no Unix bits).
func ReadKeyFile(path string) ([]byte, error) {
	if path == "" {
		return nil, ErrKeyFile
	}
	li, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrKeyMissing
		}
		return nil, ErrKeyFile
	}
	if !li.Mode().IsRegular() {
		return nil, ErrKeyFile
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrKeyFile
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(li, info) || info.Size() != KeyBytes {
		return nil, ErrKeyFile
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, ErrKeyFile
	}
	if !ownedByUs(info) {
		return nil, ErrKeyFile
	}
	key := make([]byte, KeyBytes)
	if _, err := io.ReadFull(f, key); err != nil {
		return nil, ErrKeyFile
	}
	return key, nil
}

// CreateKeyFile makes a new random key at path: mode 0600, O_EXCL, the file
// and then its folder fsynced before it returns (a caller commits its row only
// after this returns). An existing path is never overwritten: ErrKeyFile.
func CreateKeyFile(path string) ([]byte, error) {
	fresh := make([]byte, KeyBytes)
	if _, err := rand.Read(fresh); err != nil {
		return nil, ErrKeyFile
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|noFollow, 0o600)
	if err != nil {
		return nil, ErrKeyFile
	}
	_, werr := f.Write(fresh)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = SyncDir(filepath.Dir(path))
	}
	if werr != nil {
		_ = os.Remove(path)
		return nil, ErrKeyFile
	}
	return fresh, nil
}

// SyncDir fsyncs a folder so a new or removed name survives power loss.
func SyncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// CheckKeyDir refuses a key folder that is a link, not a folder, open to
// group or other, or not ours. The folder is made (0700) when absent and
// create is true.
func CheckKeyDir(dir string, create bool) error {
	if dir == "" {
		return ErrKeyFile
	}
	li, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return ErrKeyFile
		}
		li, err = os.Lstat(dir)
	}
	if errors.Is(err, os.ErrNotExist) {
		return ErrKeyMissing
	}
	if err != nil || !li.IsDir() || li.Mode()&os.ModeSymlink != 0 {
		return ErrKeyFile
	}
	if runtime.GOOS != "windows" && li.Mode().Perm()&0o077 != 0 {
		return ErrKeyFile
	}
	if !ownedByUs(li) {
		return ErrKeyFile
	}
	return nil
}
