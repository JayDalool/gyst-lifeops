package services

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/repository"
	"lifeops-tracker/internal/sealbox"
)

// The integration credential store (GYST-201 K1, plan review C1 to C12).
//
// Each stored token is one row, AES-256-GCM under its OWN 32-byte key file in
// the credentials folder (0600, never in the database, a backup, the image or
// the environment), bound to its row, integration, account, scope, key and
// generation. Deleting the key file is what makes a revoke final: a restored
// older backup holds ciphertext without a key.
//
// Not wired yet: nothing outside tests calls this until K2 (gate, markers,
// scoped transport) and K5 (AI key move). Secret.Reveal may be called only
// from this file and sealbox (internal/guard/secret_guard_test.go).

const credentialLabel = "gyst:credential:v1"

const (
	CredentialKindOAuthRefresh = "oauth_refresh"
	CredentialKindAIKey        = "ai_key"
	// CredentialKindOAuthClient is an OAuth client secret (GYST-290). It lives
	// in integration_client_secrets under a <grant>_client gate, never under
	// the grant's own name: a grant revoke clears every active row and key file
	// of its name, and must not wipe the client the other accounts share.
	CredentialKindOAuthClient = repository.KindOAuthClient
	// OAuthClientScope is the one scope_profile of a client secret row.
	OAuthClientScope = "oauth.client"
)

var (
	// ErrConnectAgain is every failure to open a credential: no row, a missing
	// or loose key file, a changed blob or row, a revoked gate. One text, so
	// nothing says which; the page shows "Connect again".
	ErrConnectAgain = userError("Connect again.")
	// ErrIntegrationOff: the gate is revoked. Nothing is stored.
	ErrIntegrationOff = userError("This integration is switched off.")
	// ErrCredentialInvalid: a field is outside its fixed shape.
	ErrCredentialInvalid = userError("That credential can't be stored.")
	// ErrCredentialFolder: the key folder can't be used. Fixed text, no path.
	ErrCredentialFolder = userError("The credential key folder can't be used, so nothing was saved.")
	// ErrCredentialStore: the database write failed.
	ErrCredentialStore = userError("The credential couldn't be saved.")
)

var (
	scopeProfilePattern = regexp.MustCompile(`^[a-z0-9_.]{2,48}$`)
	accountRefPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// CredentialStore is the store. Dir is the credentials folder (data/credentials).
type CredentialStore struct {
	Repo *repository.Repository
	Dir  string
	Now  func() time.Time
	// Audit, when set, is told about created and rotated credentials with a
	// target of the form "credential:<integration>"; no value, id or scope.
	Audit func(ctx context.Context, action, target string)

	mu sync.Mutex // one writer at a time in this process

	// crashAt is a test seam, nil in production: the tests panic from it at a
	// named point to stand for a process kill, so no cleanup after that point
	// runs (GYST-201 K1 crash tables).
	crashAt func(point string)
}

func (c *CredentialStore) crash(point string) {
	if c.crashAt != nil {
		c.crashAt(point)
	}
}

func (c *CredentialStore) now() string {
	if c.Now != nil {
		return clock.FormatInstant(c.Now())
	}
	return clock.FormatInstant(clock.System().Now())
}

func randomHex16() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewAccountRef makes the random id used for account_ref. Never an address.
func NewAccountRef() (string, error) { return randomHex16() }

// StoreInput is one connect.
type StoreInput struct {
	Integration  string
	Kind         string
	Account      string // NewAccountRef(); "" for ai_key
	ScopeProfile string
	Secret       sealbox.Secret
	// ClearLegacyAIKey also removes the old ai_settings key columns in the same
	// transaction (GYST-201 K5). Only the AI key move sets it.
	ClearLegacyAIKey bool
}

func validKind(kind string) bool {
	return kind == CredentialKindOAuthRefresh || kind == CredentialKindAIKey || kind == CredentialKindOAuthClient
}

// isClientGateName: the names whose rows are client secrets. The database
// refuses the other combinations too (credential_client_guard_insert).
func isClientGateName(name string) bool { return strings.HasSuffix(name, "_client") }

func (in StoreInput) valid() bool {
	if !integrationNamePattern.MatchString(in.Integration) || !validKind(in.Kind) || !scopeProfilePattern.MatchString(in.ScopeProfile) {
		return false
	}
	if in.Secret.Len() == 0 || in.Secret.Len() > 4096 {
		return false
	}
	if in.Account != "" && !accountRefPattern.MatchString(in.Account) {
		return false
	}
	if (in.Kind == CredentialKindOAuthRefresh) != (in.Account != "") {
		return false
	}
	// A client secret sits on a <grant>_client name, with no account and its
	// one scope profile; no other kind may sit on such a name.
	if (in.Kind == CredentialKindOAuthClient) != isClientGateName(in.Integration) {
		return false
	}
	if in.Kind == CredentialKindOAuthClient && (in.Account != "" || in.ScopeProfile != OAuthClientScope) {
		return false
	}
	return true
}

func binding(row repository.CredentialRow, generation int64) sealbox.Binding {
	return sealbox.Binding{
		Label: credentialLabel, UID: row.UID, Integration: row.Integration, Kind: row.Kind,
		Account: row.AccountRef, ScopeProfile: row.Scope, KeyID: row.KeyID, Generation: uint64(generation),
	}
}

// Store seals the secret under a new key file and commits the row. A reconnect
// ends the old row in the same transaction and deletes its key file after the
// commit. The key file is written and synced BEFORE the row commits; a failed
// commit removes the new file. A revoked gate refuses: nothing is stored.
func (c *CredentialStore) Store(ctx context.Context, in StoreInput) error {
	if !in.valid() {
		return ErrCredentialInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := sealbox.CheckKeyDir(c.Dir, true); err != nil {
		return ErrCredentialFolder
	}
	at := c.now()
	gate, err := c.Repo.EnsureGate(ctx, in.Integration, at)
	if err != nil {
		return ErrCredentialStore
	}
	if gate.State != "on" {
		return ErrIntegrationOff
	}
	old, err := c.Repo.GetActiveCredential(ctx, in.Integration, in.Kind, in.Account)
	if err != nil {
		return ErrCredentialStore
	}
	uid, err := randomHex16()
	if err != nil {
		return ErrCredentialStore
	}
	keyID, err := randomHex16()
	if err != nil {
		return ErrCredentialStore
	}
	row := repository.CredentialRow{
		UID: uid, Integration: in.Integration, Kind: in.Kind, AccountRef: in.Account,
		Scope: in.ScopeProfile, Epoch: gate.Epoch, Generation: 1, KeyID: keyID, CreatedAt: at,
	}
	key, err := sealbox.CreateKeyFile(c.keyPath(in.Integration, keyID))
	if err != nil {
		return ErrCredentialFolder
	}
	c.crash("store:keyfile")
	row.Ciphertext, row.Nonce, err = sealbox.Seal(key, binding(row, 1).AAD(), in.Secret.Reveal())
	wipe(key)
	if err != nil {
		c.removeKeyFile(in.Integration, keyID)
		return ErrCredentialStore
	}
	c.crash("store:sealed")
	oldUID := ""
	if old != nil {
		oldUID = old.UID
	}
	replace := c.Repo.ReplaceCredential
	if in.ClearLegacyAIKey {
		replace = c.Repo.ReplaceCredentialClearingAIKey
	}
	if err := replace(ctx, oldUID, at, row); err != nil {
		c.removeKeyFile(in.Integration, keyID)
		return ErrCredentialStore
	}
	c.crash("store:committed")
	if old != nil && old.KeyID != keyID {
		c.removeKeyFile(old.Integration, old.KeyID)
	}
	c.audit(ctx, AuditActionCredentialCreated, in.Integration)
	return nil
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func (c *CredentialStore) audit(ctx context.Context, action, integration string) {
	if c.Audit != nil {
		c.Audit(ctx, action, "credential:"+integration)
	}
}

// Opened is a decrypted credential with the row it was read from. Compare
// Row.Generation, KeyID and Epoch when committing a change.
type Opened struct {
	Row    repository.CredentialRow
	Secret sealbox.Secret
}

// Open returns the secret of the active row, or ErrConnectAgain. It never
// creates a key: a missing file, however it happened, is "Connect again". A
// missing key re-reads the row once, because a refresh or rotation may have
// moved it to a new key file between the read and the open (plan review C5).
func (c *CredentialStore) Open(ctx context.Context, integration, kind, account string) (Opened, error) {
	// A folder that is missing, linked, loose or not ours turns every
	// credential off (plan review C2): the files in it can't be trusted.
	if err := sealbox.CheckKeyDir(c.Dir, false); err != nil {
		return Opened{}, ErrConnectAgain
	}
	for attempt := 0; attempt < 2; attempt++ {
		row, err := c.Repo.GetActiveCredential(ctx, integration, kind, account)
		if err != nil || row == nil {
			return Opened{}, ErrConnectAgain
		}
		gate, err := c.Repo.GetGate(ctx, integration)
		if err != nil || gate == nil || gate.State != "on" || gate.Epoch != row.Epoch {
			return Opened{}, ErrConnectAgain
		}
		key, kerr := sealbox.ReadKeyFile(c.keyPath(row.Integration, row.KeyID))
		if kerr != nil {
			if errors.Is(kerr, sealbox.ErrKeyMissing) && attempt == 0 {
				continue
			}
			return Opened{}, ErrConnectAgain
		}
		plain, oerr := sealbox.Open(key, binding(*row, row.Generation).AAD(), row.Ciphertext, row.Nonce)
		wipe(key)
		if oerr != nil {
			if attempt == 0 {
				continue // the row may have been committed between read and open
			}
			return Opened{}, ErrConnectAgain
		}
		secret := sealbox.NewSecret(plain)
		wipe(plain)
		return Opened{Row: *row, Secret: secret}, nil
	}
	return Opened{}, ErrConnectAgain
}

// CommitRefresh stores a refreshed secret as generation +1 under the same key
// BEFORE the caller uses the new access token. A conflict (revoke, rotation
// or another refresh won) returns repository.ErrCredentialConflict: the caller
// drops both tokens and, per C5, calls a provider revoke only if the gate or
// row is revoked (not built here).
func (c *CredentialStore) CommitRefresh(ctx context.Context, opened Opened, fresh sealbox.Secret) error {
	if fresh.Len() == 0 || fresh.Len() > 4096 {
		return ErrCredentialInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := sealbox.CheckKeyDir(c.Dir, false); err != nil {
		return ErrConnectAgain
	}
	key, err := sealbox.ReadKeyFile(c.keyPath(opened.Row.Integration, opened.Row.KeyID))
	if err != nil {
		return ErrConnectAgain
	}
	defer wipe(key)
	ct, nonce, err := sealbox.Seal(key, binding(opened.Row, opened.Row.Generation+1).AAD(), fresh.Reveal())
	if err != nil {
		return ErrCredentialStore
	}
	c.crash("refresh:sealed")
	if err := c.Repo.CommitSealed(ctx, opened.Row, opened.Row.KeyID, ct, nonce); err != nil {
		if errors.Is(err, repository.ErrCredentialConflict) {
			return err
		}
		return ErrCredentialStore
	}
	c.crash("refresh:committed")
	return nil
}

// Rotate re-seals a credential under a new key file as generation +1, then
// deletes the old key file. It must run with the server stopped (the CLI of
// K2 takes the lock); here a conflict simply returns ErrCredentialConflict and
// the new file is removed.
func (c *CredentialStore) Rotate(ctx context.Context, integration, kind, account string) error {
	opened, err := c.Open(ctx, integration, kind, account)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	newKeyID, err := randomHex16()
	if err != nil {
		return ErrCredentialStore
	}
	newKey, err := sealbox.CreateKeyFile(c.keyPath(integration, newKeyID))
	if err != nil {
		return ErrCredentialFolder
	}
	c.crash("rotate:keyfile")
	next := opened.Row
	next.KeyID = newKeyID
	ct, nonce, err := sealbox.Seal(newKey, binding(next, opened.Row.Generation+1).AAD(), opened.Secret.Reveal())
	wipe(newKey)
	opened.Secret.Wipe()
	if err != nil {
		c.removeKeyFile(integration, newKeyID)
		return ErrCredentialStore
	}
	c.crash("rotate:sealed")
	if err := c.Repo.CommitSealed(ctx, opened.Row, newKeyID, ct, nonce); err != nil {
		c.removeKeyFile(integration, newKeyID)
		if errors.Is(err, repository.ErrCredentialConflict) {
			return err
		}
		return ErrCredentialStore
	}
	c.crash("rotate:committed")
	c.removeKeyFile(integration, opened.Row.KeyID)
	c.audit(ctx, AuditActionCredentialRotated, integration)
	return nil
}

// SweepReport lists what Sweep found. Orphans are listed, never deleted.
type SweepReport struct {
	Deleted []KeyFile // key files named by a revoked row
	Orphans []KeyFile // key files named by no row
	Missing []KeyFile // active rows whose key file is gone: "Connect again"
}

// Sweep deletes key files that belong to revoked rows, lists files no row
// names, and lists active rows whose key file is missing. A file named by an
// active row is never deleted.
func (c *CredentialStore) Sweep(ctx context.Context) (SweepReport, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var rep SweepReport
	// A folder that can't be trusted is not swept: nothing is deleted from a
	// linked, loose or foreign folder (K1 review, LOW). An absent folder is
	// only fine while no row needs a key.
	if err := sealbox.CheckKeyDir(c.Dir, false); err != nil && !errors.Is(err, sealbox.ErrKeyMissing) {
		return rep, ErrCredentialFolder
	}
	rows, err := c.Repo.ListCredentials(ctx)
	if err != nil {
		return rep, ErrCredentialStore
	}
	active := map[KeyFile]bool{}
	revoked := map[KeyFile]bool{}
	for _, r := range rows {
		k := KeyFile{Integration: r.Integration, KeyID: r.KeyID}
		if r.State == "active" {
			active[k] = true
		} else {
			revoked[k] = true
		}
	}
	files, err := c.listKeyFiles()
	if err != nil {
		return rep, err
	}
	present := map[KeyFile]bool{}
	for _, f := range files {
		present[f] = true
		switch {
		case active[f]:
		case revoked[f]:
			c.removeKeyFile(f.Integration, f.KeyID)
			rep.Deleted = append(rep.Deleted, f)
		default:
			rep.Orphans = append(rep.Orphans, f)
		}
	}
	for k := range active {
		if !present[k] {
			rep.Missing = append(rep.Missing, k)
		}
	}
	return rep, nil
}

// Remove ends the active row of (integration, kind, account) and deletes its
// key file. It is "remove the saved key": the gate is not touched, so the
// integration can take a new key at once. A missing row is not an error.
func (c *CredentialStore) Remove(ctx context.Context, integration, kind, account string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	row, err := c.Repo.GetActiveCredential(ctx, integration, kind, account)
	if err != nil {
		return ErrCredentialStore
	}
	if row == nil {
		return nil
	}
	if err := c.Repo.RevokeCredentialRow(ctx, row.UID, c.now()); err != nil {
		return ErrCredentialStore
	}
	c.crash("remove:committed")
	c.removeKeyFile(row.Integration, row.KeyID)
	return nil
}
