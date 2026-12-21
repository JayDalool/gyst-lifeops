package services

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"

	"lifeops-tracker/internal/sealbox"
)

// The duplicate-account match (GYST-291 rule (d), CTO 2026-12-21). GYST never
// stores an account's address. To refuse the same account twice it keeps, in
// integration_connections.external_ref, an HMAC of the identity under a random
// 32-byte match value: "h1:" + hex(HMAC-SHA256(match, integration || 0x00 ||
// identity)). Equality needs no unsealing, and a plain hash would be guessable
// from a list of addresses, which is why it is a keyed HMAC.
//
// The match value lives in <integration>.match in the credential folder: 0600,
// made once with O_EXCL and read with the sealbox helpers (a link, a loose mode
// or a wrong size is refused). Its name fits no key-file pattern, so no revoke
// or sweep deletes it. If it is missing while an account row of the integration
// holds an external_ref, connect is refused (match_unavailable): re-making it
// would make every saved HMAC wrong and let a duplicate through.

// ErrMatchUnavailable: the match value can't be read, or must not be made.
var ErrMatchUnavailable = errors.New("match value unavailable")

const externalRefPrefix = "h1:"

func (c *CredentialStore) matchPath(integration string) string {
	return filepath.Join(c.Dir, integration+".match")
}

// MatchFileName is the file's name, for the sweep tests.
func MatchFileName(integration string) string { return integration + ".match" }

// matchKey returns the integration's match value. make says whether it may be
// created: only while no account row of the integration holds an external_ref.
func (c *CredentialStore) matchKey(integration string, create bool) ([]byte, error) {
	if err := sealbox.CheckKeyDir(c.Dir, true); err != nil {
		return nil, ErrMatchUnavailable
	}
	key, err := sealbox.ReadKeyFile(c.matchPath(integration))
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, sealbox.ErrKeyMissing) || !create {
		return nil, ErrMatchUnavailable
	}
	key, err = sealbox.CreateKeyFile(c.matchPath(integration))
	if err != nil {
		// Another writer won the race, or the path is not ours: read what is
		// there and let the helper's own checks decide.
		if key, err = sealbox.ReadKeyFile(c.matchPath(integration)); err != nil {
			return nil, ErrMatchUnavailable
		}
	}
	return key, nil
}

// identityRef is the external_ref of an identity. identity is the trimmed,
// lower-cased address on Google and the account id on Zoho; the caller
// normalises it and drops it right after.
func identityRef(key []byte, integration, identity string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(integration))
	m.Write([]byte{0})
	m.Write([]byte(identity))
	return externalRefPrefix + hex.EncodeToString(m.Sum(nil))
}

// normalizeIdentity is the form that is compared: Google addresses are case
// insensitive and may carry stray spaces; a Zoho account id is used as sent.
func normalizeIdentity(integration, identity string) string {
	identity = strings.TrimSpace(identity)
	if integration == IntegrationGoogleCalendar || integration == IntegrationGoogleMail {
		return strings.ToLower(identity)
	}
	return identity
}
