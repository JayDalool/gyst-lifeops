package services

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"lifeops-tracker/internal/sealbox"
)

// Key files of the credential store (GYST-201 K1). One file per credential:
// <dir>/<integration>.<key_id>.key. The integration is in the name so a
// revoke deletes EVERY key file of it by name, whatever rows say (plan review
// C1): a backup restored after the revoke may name a key the revoke never saw.

var (
	integrationNamePattern = regexp.MustCompile(`^[a-z_]{2,32}$`)
	keyIDPattern           = regexp.MustCompile(`^[0-9a-f]{32}$`)
	keyFileNamePattern     = regexp.MustCompile(`^([a-z_]{2,32})\.([0-9a-f]{32})\.key$`)
)

func keyFileName(integration, keyID string) string { return integration + "." + keyID + ".key" }

func (c *CredentialStore) keyPath(integration, keyID string) string {
	return filepath.Join(c.Dir, keyFileName(integration, keyID))
}

// KeyFile is one key file found in the folder.
type KeyFile struct {
	Integration string
	KeyID       string
}

// listKeyFiles returns the key files by name. A name that doesn't fit the
// pattern is not a key file and is never touched.
func (c *CredentialStore) listKeyFiles() ([]KeyFile, error) {
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, ErrCredentialFolder
	}
	var out []KeyFile
	for _, e := range entries {
		m := keyFileNamePattern.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		out = append(out, KeyFile{Integration: m[1], KeyID: m[2]})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Integration != out[j].Integration {
			return out[i].Integration < out[j].Integration
		}
		return out[i].KeyID < out[j].KeyID
	})
	return out, nil
}

// KeyFilesOf lists the key files named for one integration.
func (c *CredentialStore) KeyFilesOf(integration string) ([]KeyFile, error) {
	if !integrationNamePattern.MatchString(integration) {
		return nil, ErrCredentialInvalid
	}
	all, err := c.listKeyFiles()
	if err != nil {
		return nil, err
	}
	var out []KeyFile
	for _, k := range all {
		if k.Integration == integration {
			out = append(out, k)
		}
	}
	return out, nil
}

// RemoveKeyFilesOf deletes every key file named for the integration and syncs
// the folder. It returns how many went and the first failure; it keeps going
// after a failure so one stuck file can't keep the rest alive.
func (c *CredentialStore) RemoveKeyFilesOf(integration string) (int, error) {
	files, err := c.KeyFilesOf(integration)
	if err != nil {
		return 0, err
	}
	// Never delete inside a folder that is linked, loose or not ours: the
	// revoke is then reported as not finished and retried (plan review C2).
	if len(files) > 0 {
		if err := sealbox.CheckKeyDir(c.Dir, false); err != nil {
			return 0, ErrCredentialFolder
		}
	}
	removed := 0
	var first error
	for _, k := range files {
		if err := os.Remove(c.keyPath(k.Integration, k.KeyID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			if first == nil {
				first = ErrCredentialFolder
			}
			continue
		}
		removed++
	}
	if removed > 0 {
		if err := sealbox.SyncDir(c.Dir); err != nil && first == nil {
			first = ErrCredentialFolder
		}
	}
	return removed, first
}

// removeKeyFile deletes one key file by exact name (our own, just made or just
// replaced) and syncs the folder.
func (c *CredentialStore) removeKeyFile(integration, keyID string) {
	if !integrationNamePattern.MatchString(integration) || !keyIDPattern.MatchString(keyID) {
		return
	}
	if err := os.Remove(c.keyPath(integration, keyID)); err == nil {
		_ = sealbox.SyncDir(c.Dir)
	}
}
