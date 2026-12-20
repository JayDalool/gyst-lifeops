package services

import (
	"context"
	"errors"
	"os"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// The AI key lives in the credential store (GYST-201 K5). ai_settings keeps
// only the provider and the two model names. Until the move has run, the old
// ciphertext columns and ai_settings.key are the only copy.

const aiKeyScope = "ai.chat"

// aiStore returns the credential store, or nil in a build that has none wired
// (tests of the old path).
func (s *Service) aiStore() *CredentialStore {
	if s.Gate == nil {
		return nil
	}
	return s.Gate.Store
}

// MoveAIKey moves a key saved by an older binary into the store. Call it once
// at start, before the loops. Order, so no moment holds the key nowhere:
//  1. open the old ciphertext in memory;
//  2. write and fsync the new key file;
//  3. in one transaction insert the new row and NULL the old columns;
//  4. delete ai_settings.key.
//
// A crash before 3 leaves the old columns working (a spare key file is listed
// by the sweep); after 3 the new row works and step 4 is repeated at the next
// start. A revoke marker or a revoked gate wins: nothing is copied and the old
// columns are cleared, so a restored database cannot bring a revoked key back.
// It never runs against anything but the configured paths and writes no key
// text anywhere.
func (s *Service) MoveAIKey(ctx context.Context) error {
	st := s.aiStore()
	if st == nil {
		return nil
	}
	s.aiMu.Lock()
	defer s.aiMu.Unlock()
	row, err := s.Repo.GetAISettings()
	if err != nil {
		return ErrAIStore
	}
	if row == nil || row.KeyCiphertext == nil {
		s.dropLegacyKeyFile()
		return nil
	}
	present, merr := s.Gate.markerExists(row.Provider)
	if merr != nil {
		return ErrAIStore // can't tell: change nothing, AI stays on the old path's refusal
	}
	if present {
		return s.clearLegacy(ctx)
	}
	plain, ok := s.decryptRow(row)
	if !ok {
		// Key file missing or ciphertext damaged: nothing to move. The old
		// columns stay so the page keeps saying the key can't be read.
		return nil
	}
	err = st.Store(ctx, StoreInput{
		Integration: row.Provider, Kind: CredentialKindAIKey, ScopeProfile: aiKeyScope,
		Secret: sealbox.NewSecret([]byte(plain)), ClearLegacyAIKey: true,
	})
	switch {
	case err == nil:
		st.crash("aimove:committed")
		s.dropLegacyKeyFile()
		return nil
	case errors.Is(err, ErrIntegrationOff):
		return s.clearLegacy(ctx)
	default:
		return err
	}
}

func (s *Service) clearLegacy(ctx context.Context) error {
	if _, err := s.Repo.ClearAIKey(clock.FormatInstant(s.Now())); err != nil {
		return ErrAIStore
	}
	s.dropLegacyKeyFile()
	return nil
}

// dropLegacyKeyFile deletes the old data key by its exact configured path. A
// link or a missing file is left alone: it only ever removes a regular file.
func (s *Service) dropLegacyKeyFile() {
	p := s.dataKeyPath()
	if p == "" {
		return
	}
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
		_ = os.Remove(p)
	}
}

// aiKeyText is the one place the saved AI key leaves the Secret type: it goes
// to the provider client through AIEffective, as it always did. It opens the
// ai_key row of the provider ITSELF (gate asked first), so no caller can hand it
// another credential to reveal: an OAuth or any other stored token is never
// turned into text here. Only ai_settings.go may call it (a guard test).
func (s *Service) aiKeyText(ctx context.Context, provider string) (string, error) {
	o, err := s.aiKeyOpen(ctx, provider)
	if err != nil {
		return "", err
	}
	return string(o.Secret.Reveal()), nil
}

// aiKeyOpen returns the stored key of the provider, with the gate asked first.
func (s *Service) aiKeyOpen(ctx context.Context, provider string) (Opened, error) {
	if err := s.Gate.Allowed(ctx, provider); err != nil {
		return Opened{}, err
	}
	return s.aiStore().Open(ctx, provider, CredentialKindAIKey, "")
}

func (s *Service) hasStoredAIKey(ctx context.Context, provider string) bool {
	r, err := s.Repo.GetActiveCredential(ctx, provider, CredentialKindAIKey, "")
	return err == nil && r != nil
}

var errAIOff = userError("AI for this provider is switched off. Turn it on under Integrations first.")

func mapStoreError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrIntegrationOff):
		return errAIOff
	case errors.Is(err, ErrCredentialFolder):
		return ErrAIKeyFile
	default:
		return ErrAIStore
	}
}

var _ = repository.AISettingsRow{}
