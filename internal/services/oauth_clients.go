package services

import (
	"context"
	"regexp"

	"lifeops-tracker/internal/clock"
	"lifeops-tracker/internal/sealbox"
)

// OAuth client pairs (GYST-290, ADR 0017 section 2b). The client ID is plain
// text in integration_connections (the grant row); the client secret is a
// sealed row of kind oauth_client under the <grant>_client gate. Nothing here
// logs, returns or audits either value: the card may show only that a pair is
// saved, when, and the last 4 characters of the ID.

var (
	// ErrClientInvalid: the grant or a field is outside its shape. One text.
	ErrClientInvalid = userError("That client ID or secret can't be saved.")

	clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)
)

// ClientPair is what the card may know about a grant's client.
type ClientPair struct {
	Saved   bool
	SavedAt string // instant of the secret row, as stored
	IDLast4 string // never more than 4 characters of the client ID
}

func isOAuthGrant(grant string) bool {
	for _, g := range OAuthGrants {
		if g == grant {
			return true
		}
	}
	return false
}

// SaveClient stores a grant's client pair, replacing an earlier one: the old
// secret row is ended in the same transaction that inserts the new one, and its
// key file is deleted after the commit (CredentialStore.Store).
func (s *Service) SaveClient(ctx context.Context, grant, clientID string, secret sealbox.Secret) error {
	store := s.aiStore()
	if store == nil || !isOAuthGrant(grant) {
		return ErrClientInvalid
	}
	if !clientIDPattern.MatchString(clientID) || secret.Len() == 0 || secret.Len() > 4096 {
		return ErrClientInvalid
	}
	if err := store.Store(ctx, StoreInput{
		Integration: ClientGate(grant), Kind: CredentialKindOAuthClient, ScopeProfile: OAuthClientScope, Secret: secret,
	}); err != nil {
		return err
	}
	if err := s.Repo.UpsertClientID(ctx, grant, clientID, clock.FormatInstant(s.Now())); err != nil {
		// A secret without its ID is useless and half a pair: take it out again,
		// so the card never shows "Saved" for a pair the next connect can't use.
		_ = store.Remove(ctx, ClientGate(grant), CredentialKindOAuthClient, "")
		return ErrCredentialStore
	}
	return nil
}

// RemoveClient removes the secret row and its key file, then the client ID.
// The grant's own gate and tokens are not touched: a client secret alone
// grants no access, and it is never "revoked" from the page.
func (s *Service) RemoveClient(ctx context.Context, grant string) error {
	store := s.aiStore()
	if store == nil || !isOAuthGrant(grant) {
		return ErrClientInvalid
	}
	if err := store.Remove(ctx, ClientGate(grant), CredentialKindOAuthClient, ""); err != nil {
		return err
	}
	if err := s.Repo.ClearClientID(ctx, grant, clock.FormatInstant(s.Now())); err != nil {
		return ErrCredentialStore
	}
	return nil
}

// ClientState reads the card facts. A read error shows as not saved.
func (s *Service) ClientState(ctx context.Context, grant string) ClientPair {
	var out ClientPair
	if !isOAuthGrant(grant) {
		return out
	}
	row, err := s.Repo.GetActiveCredential(ctx, ClientGate(grant), CredentialKindOAuthClient, "")
	if err != nil || row == nil {
		return out
	}
	g, err := s.Repo.GetConnectionGrant(ctx, grant)
	if err != nil || g == nil || g.ClientID == "" {
		return out
	}
	out.Saved, out.SavedAt = true, row.CreatedAt
	if id := g.ClientID; len(id) >= 8 {
		out.IDLast4 = id[len(id)-4:]
	}
	return out
}
