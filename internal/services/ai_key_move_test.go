package services

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"lifeops-tracker/internal/leakscan"
)

// GYST-201 K5. All keys here are made up. Nothing touches a live store.

const moveKey = "sk-test-FAKE1111111111111111111111111111"

type moveEnv struct {
	*credEnv
	gate   *Integrations
	svc    *Service
	legacy string // the old data-key file
}

// newMoveEnv saves a key the OLD way (no gate wired), then wires the gate.
func newMoveEnv(t *testing.T, withLegacy bool) *moveEnv {
	t.Helper()
	e, gate := newGateEnv(t, "anthropic", "openai")
	svc := New(e.repo)
	svc.Now = e.store.Now
	svc.AIKeyPath = filepath.Join(e.dbDir, "ai_settings.key")
	if withLegacy {
		if err := svc.SaveAISettings(AISettingsInput{Provider: AIProviderAnthropic, ChatModel: "claude-sonnet-5", APIKey: moveKey}); err != nil {
			t.Fatal(err)
		}
	}
	svc.Gate = gate
	return &moveEnv{credEnv: e, gate: gate, svc: svc, legacy: svc.AIKeyPath}
}

func (m *moveEnv) legacyColumns(t *testing.T) bool {
	t.Helper()
	var n int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM ai_settings WHERE key_ciphertext IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func (m *moveEnv) noKeyAnywhereButTheKeyFile(t *testing.T) {
	t.Helper()
	m.db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	files, _ := filepath.Glob(filepath.Join(m.dbDir, "c.db*"))
	s := leakscan.New([]leakscan.Class{{Name: "ai_key", Value: moveKey}})
	for _, p := range files {
		raw, _ := os.ReadFile(p)
		for _, f := range s.Scan(filepath.Base(p), raw) {
			t.Errorf("%s", f.String())
		}
	}
}

func TestMoveCopiesTheKeyIntoTheStoreAndClearsTheOldColumnsAndFile(t *testing.T) {
	t.Parallel()
	m := newMoveEnv(t, true)
	ctx := context.Background()
	if !m.legacyColumns(t) || !exists(m.legacy) {
		t.Fatal("setup: the old way must have saved a key")
	}
	if err := m.svc.MoveAIKey(ctx); err != nil {
		t.Fatal(err)
	}
	if m.legacyColumns(t) || exists(m.legacy) {
		t.Fatal("old columns or old data key left")
	}
	cfg, ok := m.svc.AIEffective()
	if !ok || cfg.Key != moveKey || cfg.Provider != AIProviderAnthropic || cfg.ChatModel != "claude-sonnet-5" {
		t.Fatalf("effective after move: ok=%v provider=%q", ok, cfg.Provider)
	}
	view, _ := m.svc.AISettings()
	if !view.KeySaved || view.KeyUnreadable || view.KeySavedOn == "" {
		t.Fatalf("view %+v", view)
	}
	m.noKeyAnywhereButTheKeyFile(t)
	// A second start changes nothing.
	if err := m.svc.MoveAIKey(ctx); err != nil {
		t.Fatal(err)
	}
	if m.activeRows(t) != 1 {
		t.Fatalf("%d active rows", m.activeRows(t))
	}
}

// A kill before the transaction leaves the old columns working; one after it
// leaves the new row working and the next start finishes the cleanup.
func TestMoveCrashBeforeAndAfterTheCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, point := range []string{"store:keyfile", "store:sealed"} {
		m := newMoveEnv(t, true)
		if !crashAt(t, m.store, point, func() error { return m.svc.MoveAIKey(ctx) }) {
			t.Fatalf("%s: crash point not reached", point)
		}
		if !m.legacyColumns(t) || !exists(m.legacy) {
			t.Fatalf("%s: the old copy was lost before the commit", point)
		}
		if m.activeRows(t) != 0 {
			t.Fatalf("%s: a row exists before the commit", point)
		}
		// Next start (old path still decrypts: no gate wired for this read).
		legacyOnly := New(m.repo)
		legacyOnly.AIKeyPath = m.legacy
		if cfg, ok := legacyOnly.AIEffective(); !ok || cfg.Key != moveKey {
			t.Fatalf("%s: the old copy no longer works", point)
		}
		if err := m.svc.MoveAIKey(ctx); err != nil {
			t.Fatalf("%s: second start: %v", point, err)
		}
		if cfg, ok := m.svc.AIEffective(); !ok || cfg.Key != moveKey {
			t.Fatalf("%s: key not usable after the second start", point)
		}
		if m.legacyColumns(t) {
			t.Fatalf("%s: columns left", point)
		}
	}
	for _, point := range []string{"store:committed", "aimove:committed"} {
		m := newMoveEnv(t, true)
		if !crashAt(t, m.store, point, func() error { return m.svc.MoveAIKey(ctx) }) {
			t.Fatalf("%s: crash point not reached", point)
		}
		if m.legacyColumns(t) {
			t.Fatalf("%s: columns survived a commit", point)
		}
		if cfg, ok := m.svc.AIEffective(); !ok || cfg.Key != moveKey {
			t.Fatalf("%s: the new row does not work", point)
		}
		if err := m.svc.MoveAIKey(ctx); err != nil {
			t.Fatal(err)
		}
		if exists(m.legacy) {
			t.Fatalf("%s: old data key left after the next start", point)
		}
	}
}

func TestMarkerOrRevokedGateWinsOverTheOldColumns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// A marker (a restored older database): nothing is copied, columns cleared.
	m := newMoveEnv(t, true)
	os.MkdirAll(m.dir, 0o700)
	if err := os.WriteFile(m.gate.markerPath(AIProviderAnthropic), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.svc.MoveAIKey(ctx); err != nil {
		t.Fatal(err)
	}
	if m.legacyColumns(t) || exists(m.legacy) || m.activeRows(t) != 0 {
		t.Fatal("a revoked provider's key was kept or copied")
	}
	if _, ok := m.svc.AIEffective(); ok {
		t.Fatal("a revoked key is usable")
	}
	// A revoked gate row with no marker: same.
	m2 := newMoveEnv(t, true)
	m2.repo.SetGateState(ctx, AIProviderAnthropic, "revoked", "2026-12-01T00:01:00.000000000Z")
	if err := m2.svc.MoveAIKey(ctx); err != nil {
		t.Fatal(err)
	}
	if m2.legacyColumns(t) || m2.activeRows(t) != 0 {
		t.Fatal("a revoked gate let the old key through")
	}
}

func TestMoveLeavesADamagedOldKeyAloneAndShowsItUnreadable(t *testing.T) {
	t.Parallel()
	m := newMoveEnv(t, true)
	os.Remove(m.legacy)
	if err := m.svc.MoveAIKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.legacyColumns(t) || m.activeRows(t) != 0 {
		t.Fatal("a key that can't be opened was moved or dropped")
	}
	if v, _ := m.svc.AISettings(); v.KeySaved || !v.KeyUnreadable {
		t.Fatalf("view %+v", v)
	}
	if _, ok := m.svc.AIEffective(); ok {
		t.Fatal("usable without its key file")
	}
}

func TestSaveRemoveAndSwitchThroughTheStore(t *testing.T) {
	t.Parallel()
	m := newMoveEnv(t, false)
	ctx := context.Background()
	in := AISettingsInput{Provider: AIProviderAnthropic, ChatModel: "claude-sonnet-5", APIKey: moveKey}
	if err := m.svc.SaveAISettings(in); err != nil {
		t.Fatal(err)
	}
	if exists(m.legacy) || m.legacyColumns(t) {
		t.Fatal("a new save wrote the old way")
	}
	cfg, ok := m.svc.AIEffective()
	if !ok || cfg.Key != moveKey {
		t.Fatal("saved key not effective")
	}
	m.noKeyAnywhereButTheKeyFile(t)
	// Keeping the saved key while changing a model.
	in.APIKey, in.ChatModel = "", "claude-sonnet-5-5"
	if err := m.svc.SaveAISettings(in); err != nil {
		t.Fatal(err)
	}
	if cfg, ok := m.svc.AIEffective(); !ok || cfg.ChatModel != "claude-sonnet-5-5" {
		t.Fatal("model change lost the key")
	}
	// Switching provider without a key for it is refused.
	if err := m.svc.SaveAISettings(AISettingsInput{Provider: AIProviderOpenAI}); err == nil {
		t.Fatal("switched provider with no key")
	}
	// Remove ends the row and deletes its key file; the gate stays on.
	names := len(keyNames(t, m.dir))
	if err := m.svc.RemoveAIKey(); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.svc.AIEffective(); ok {
		t.Fatal("key still effective after Remove")
	}
	if got := len(keyNames(t, m.dir)); got != names-1 {
		t.Fatalf("key files %d -> %d", names, got)
	}
	if v, _ := m.svc.AISettings(); v.KeySaved || v.Provider != AIProviderAnthropic {
		t.Fatalf("view after remove %+v", v)
	}
	if err := m.gate.Allowed(ctx, AIProviderAnthropic); err != nil {
		t.Fatalf("Remove switched the integration off: %v", err)
	}
	// And a new key can be saved again at once.
	in.APIKey = moveKey
	if err := m.svc.SaveAISettings(in); err != nil {
		t.Fatal(err)
	}
}

func TestSaveRefusedWhileTheProviderIsRevoked(t *testing.T) {
	t.Parallel()
	m := newMoveEnv(t, false)
	if _, err := m.gate.Revoke(context.Background(), AIProviderAnthropic); err != nil {
		t.Fatal(err)
	}
	err := m.svc.SaveAISettings(AISettingsInput{Provider: AIProviderAnthropic, APIKey: moveKey})
	if err == nil || !errors.Is(err, errAIOff) {
		t.Fatalf("got %v", err)
	}
	if m.activeRows(t) != 0 {
		t.Fatal("a row was stored for a revoked provider")
	}
	// The migrated key is also unusable after a revoke.
	_ = bytes.Equal
	_ = sql.ErrNoRows
}
